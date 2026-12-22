package zoroval

import "strings"

// Reading Gemini generateContent calls, streamed or not, from the Gemini API and Vertex AI.

var geminiParams = [][2]string{
	{"temperature", "gen_ai.request.temperature"}, {"topP", "gen_ai.request.top_p"}, {"topK", "gen_ai.request.top_k"},
	{"maxOutputTokens", "gen_ai.request.max_tokens"}, {"frequencyPenalty", "gen_ai.request.frequency_penalty"},
	{"presencePenalty", "gen_ai.request.presence_penalty"}, {"seed", "gen_ai.request.seed"}, {"candidateCount", "gen_ai.request.choice.count"},
}

type geminiReply struct {
	name       string // the model, from the path
	streamed   bool
	id, model  string
	blocked    string
	failure    string
	tokens     any
	candidates map[int]*candidate
}

type candidate struct {
	parts     []any // provider parts; texts of the same kind are joined
	reason    string
	grounding any
}

func newGeminiReply(path string) *geminiReply {
	name, method, _ := strings.Cut(path[strings.LastIndexByte(path, '/')+1:], ":")
	return &geminiReply{name: name, streamed: strings.HasPrefix(method, "stream"), candidates: map[int]*candidate{}}
}

func (r *geminiReply) accepts(body any) bool { return get(body, "contents") != nil }

func (r *geminiReply) request(s *span, body any, p *pacer) {
	s.model(r.name)
	s.set("gen_ai.request.stream", r.streamed)
	s.params(get(body, "generationConfig"), geminiParams, get(body, "generationConfig", "stopSequences"))
	limit := s.client.cfg.maxContentBytes * 2 / 3
	if parts := geminiParts(list(get(body, "systemInstruction", "parts"))); len(parts) > 0 {
		s.content("gen_ai.system_instructions", parts, limit, p)
	}
	messages := []any{}
	for _, m := range list(get(body, "contents")) {
		p.did(256)
		parts := list(get(m, "parts"))
		role := "user"
		if get(m, "role") == "model" {
			role = "assistant"
		} else if len(parts) > 0 && get(parts[0], "functionResponse") != nil {
			role = "tool"
		}
		messages = append(messages, message(role, geminiParts(parts)))
	}
	s.content("gen_ai.input.messages", messages, limit, p)
	if tools := list(get(body, "tools")); len(tools) > 0 {
		s.content("gen_ai.tool.definitions", tools, limit/4, p)
	}
}

func geminiCall(part any) toolCall {
	call := get(part, "functionCall")
	return toolCall{get(call, "id"), get(call, "name"), jsonText(get(call, "args"))}
}

func geminiMedia(mime, uri, data string) object {
	kind, _, _ := strings.Cut(mime, "/")
	if kind != "image" && kind != "audio" && kind != "video" {
		kind = "file"
	}
	return media{kind: kind, uri: uri, mime: mime, data: data}.part()
}

func geminiParts(parts []any) []any {
	out := []any{}
	for _, part := range parts {
		switch {
		case get(part, "text") != nil:
			kind := "text"
			if isTrue(get(part, "thought")) {
				kind = "reasoning"
			}
			out = append(out, object{{"type", kind}, {"content", get(part, "text")}})
		case get(part, "functionCall") != nil:
			out = append(out, geminiCall(part).part())
		case get(part, "functionResponse") != nil:
			f := get(part, "functionResponse")
			out = append(out, object{{"type", "tool_call_response"}, {"id", get(f, "id")}, {"name", get(f, "name")}, {"response", stripInlineMedia(get(f, "response"))}})
		case get(part, "inlineData") != nil:
			d := get(part, "inlineData")
			out = append(out, geminiMedia(str(get(d, "mimeType")), "", str(get(d, "data"))))
		case get(part, "fileData") != nil:
			d := get(part, "fileData")
			out = append(out, geminiMedia(str(get(d, "mimeType")), str(get(d, "fileUri")), ""))
		case get(part, "executableCode") != nil: // code that Gemini wrote and ran itself
			out = append(out, toolCall{nil, "code_execution", str(get(part, "executableCode", "code"))}.part())
		case get(part, "codeExecutionResult") != nil:
			out = append(out, object{{"type", "tool_call_response"}, {"name", "code_execution"}, {"response", get(part, "codeExecutionResult", "output")}})
		default:
			if o, ok := part.(object); ok && len(o) > 0 && o[0].key != "thoughtSignature" {
				out = append(out, object{{"type", o[0].key}})
			}
		}
	}
	return out
}

func (r *geminiReply) complete(body any) { r.observe(body) }

func (r *geminiReply) observe(event any) {
	if id := str(get(event, "responseId")); id != "" {
		r.id = id
	}
	if model := str(get(event, "modelVersion")); model != "" {
		r.model = model
	}
	if u := get(event, "usageMetadata"); u != nil {
		r.tokens = u
	}
	if reason := str(get(event, "promptFeedback", "blockReason")); reason != "" {
		r.blocked = reason
	}
	if e := get(event, "error"); e != nil {
		if r.failure = str(get(e, "message")); r.failure == "" {
			r.failure = "stream error"
		}
	}
	for _, c := range list(get(event, "candidates")) {
		k := r.candidates[index(c)]
		if k == nil {
			k = &candidate{}
			r.candidates[index(c)] = k
		}
		k.parts = append(k.parts, list(get(c, "content", "parts"))...)
		if reason := str(get(c, "finishReason")); reason != "" {
			k.reason = reason
		}
		if g := get(c, "groundingMetadata"); g != nil {
			k.grounding = g
		}
	}
}

// joined puts the pieces of a streamed text together again.
func joined(parts []any) []any {
	out := []any{}
	var text strings.Builder
	thought, open := false, false
	flush := func() {
		if open && text.Len() > 0 {
			o := object{{"text", text.String()}}
			if thought {
				o = append(o, member{"thought", true})
			}
			out = append(out, o)
		}
		text.Reset()
		open = false
	}
	for _, part := range parts {
		t, isText := get(part, "text").(string)
		if !isText {
			flush()
			out = append(out, part)
			continue
		}
		if kind := isTrue(get(part, "thought")); !open || kind != thought {
			flush()
			thought, open = kind, true
		}
		text.WriteString(t)
	}
	flush()
	return out
}

func (r *geminiReply) result() result {
	out := result{id: r.id, model: r.model, errType: "APIError", err: r.failure}
	for _, i := range sortedKeys(r.candidates) {
		k := r.candidates[i]
		raw := joined(k.parts)
		parts := geminiParts(raw)
		if queries := list(get(k.grounding, "webSearchQueries")); len(queries) > 0 { // a search Gemini ran, before its answer
			sources := []any{}
			for _, chunk := range list(get(k.grounding, "groundingChunks")) {
				if web, ok := get(chunk, "web").(object); ok {
					sources = append(sources, web)
				}
			}
			parts = append([]any{
				toolCall{nil, "google_search", jsonText(object{{"queries", queries}})}.part(),
				object{{"type", "tool_call_response"}, {"name", "google_search"}, {"response", object{{"sources", sources}}}},
			}, parts...)
		}
		m := message("assistant", parts)
		if k.reason != "" {
			m = append(m, member{"finish_reason", k.reason})
			out.reasons = append(out.reasons, k.reason)
		}
		out.messages = append(out.messages, m)
		for _, part := range raw {
			if get(part, "functionCall") != nil {
				out.calls = append(out.calls, geminiCall(part))
			}
		}
	}
	if len(out.messages) == 0 && r.blocked != "" {
		out.messages = []any{append(message("assistant", []any{}), member{"finish_reason", r.blocked})}
		out.reasons = []string{r.blocked}
	}
	count := func(key string) *int64 {
		if n, ok := num(get(r.tokens, key)); ok {
			i := int64(n)
			return &i
		}
		return nil
	}
	out.usage = usage{input: count("promptTokenCount"), output: count("candidatesTokenCount"),
		cacheRead: count("cachedContentTokenCount"), reasoning: count("thoughtsTokenCount")}
	if t := out.usage.reasoning; t != nil { // thinking is part of the output, as with the other providers
		total := *t
		if out.usage.output != nil {
			total += *out.usage.output
		}
		out.usage.output = &total
	}
	return out
}
