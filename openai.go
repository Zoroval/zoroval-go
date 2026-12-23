package zoroval

import (
	"strings"
)

// Reading OpenAI calls: Chat Completions and Responses, streamed or not, from the official API and
// the many providers that speak the same format. The span has the same shape as in the other
// Zoroval SDKs. Worker only.

// ---- request

var requestParams = [][2]string{
	{"temperature", "gen_ai.request.temperature"}, {"top_p", "gen_ai.request.top_p"},
	{"max_tokens", "gen_ai.request.max_tokens"}, {"max_completion_tokens", "gen_ai.request.max_tokens"},
	{"max_output_tokens", "gen_ai.request.max_tokens"}, {"frequency_penalty", "gen_ai.request.frequency_penalty"},
	{"presence_penalty", "gen_ai.request.presence_penalty"}, {"seed", "gen_ai.request.seed"}, {"n", "gen_ai.request.choice.count"},
}

func (r *reply) accepts(body any) bool {
	if r.api == apiOpenAIChat {
		return get(body, "messages") != nil
	}
	return get(body, "input") != nil || get(body, "prompt") != nil || get(body, "previous_response_id") != nil
}

func (r *reply) request(s *span, body any, p *pacer) {
	s.model(str(get(body, "model")))
	s.set("gen_ai.request.stream", isTrue(get(body, "stream")))
	s.params(body, requestParams, get(body, "stop"))
	s.setUser(str(get(body, "user")))
	s.setUser(str(get(body, "safety_identifier")))
	limit := s.client.cfg.maxContentBytes * 2 / 3
	if r.api == apiOpenAIChat {
		s.content("gen_ai.input.messages", chatInput(list(get(body, "messages")), p), limit, p)
	} else {
		if previous := str(get(body, "previous_response_id")); previous != "" {
			s.set("gen_ai.openai.previous_response_id", previous)
			if s.parent != (spanID{}) {
				if len(s.client.chained) > 10_000 { // turns that never ended
					clear(s.client.chained)
				}
				s.client.chained[s.trace] = struct{}{}
			}
		}
		id := str(get(body, "conversation"))
		if id == "" {
			id = str(get(body, "conversation", "id"))
		}
		if id != "" && s.conversation == "" {
			s.set("gen_ai.conversation.id", id)
		}
		if text := get(body, "instructions"); str(text) != "" {
			s.content("gen_ai.system_instructions", []any{textPart(text)}, limit, p)
		}
		s.content("gen_ai.input.messages", responsesInput(get(body, "input"), p), limit, p)
	}
	if tools := list(get(body, "tools")); len(tools) > 0 {
		s.content("gen_ai.tool.definitions", tools, limit/4, p)
	}
}

func noted(text, notes any) object {
	part := textPart(text)
	if l := list(notes); len(l) > 0 {
		part = append(part, member{"annotations", stripInlineMedia(l)})
	}
	return part
}

func contentParts(content any) []any {
	if text, ok := content.(string); ok {
		return []any{textPart(text)}
	}
	parts := []any{}
	for _, item := range list(content) {
		switch kind := str(get(item, "type")); kind {
		case "text", "input_text", "output_text":
			parts = append(parts, noted(get(item, "text"), get(item, "annotations")))
		case "refusal":
			parts = append(parts, object{{"type", "refusal"}, {"content", get(item, "refusal")}})
		case "image_url", "input_image":
			uri := str(get(item, "image_url"))
			if uri == "" {
				uri = str(get(item, "image_url", "url"))
			}
			parts = append(parts, media{kind: "image", uri: uri}.part())
		case "input_audio", "audio":
			parts = append(parts, media{kind: "audio", data: str(get(item, "input_audio", "data")), mime: str(get(item, "input_audio", "format"))}.part())
		case "file", "input_file":
			parts = append(parts, media{kind: "file", data: str(get(item, "file", "file_data"))}.part())
		case "":
			parts = append(parts, object{{"type", "unknown"}})
		default:
			parts = append(parts, object{{"type", kind}})
		}
	}
	return parts
}

func reasoningText(source any) string {
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if text := str(get(source, key)); text != "" {
			return text
		}
	}
	var b strings.Builder
	for _, d := range list(get(source, "reasoning_details")) {
		if text := str(get(d, "text")); text != "" {
			b.WriteString(text)
		} else {
			b.WriteString(str(get(d, "summary")))
		}
	}
	return b.String()
}

func chatParts(content, notes any) []any {
	parts := contentParts(content)
	if l := list(notes); len(l) > 0 {
		for i, part := range parts {
			if o := part.(object); o.get("type") == "text" {
				if o.get("annotations") == nil {
					parts[i] = append(o, member{"annotations", stripInlineMedia(l)})
				}
				break
			}
		}
	}
	return parts
}

func chatToolCalls(msg any) []toolCall {
	var out []toolCall
	for _, c := range list(get(msg, "tool_calls")) {
		out = append(out, toolCall{get(c, "id"), get(c, "function", "name"), get(c, "function", "arguments")})
	}
	return out
}

func chatInput(messages []any, p *pacer) []any {
	out := []any{}
	for _, msg := range messages {
		p.did(256)
		role := get(msg, "role")
		var parts []any
		if role == "tool" || role == "function" {
			parts = []any{object{{"type", "tool_call_response"}, {"id", get(msg, "tool_call_id")}, {"response", stripInlineMedia(get(msg, "content"))}}}
		} else {
			parts = chatParts(get(msg, "content"), get(msg, "annotations"))
			for _, c := range chatToolCalls(msg) {
				parts = append(parts, c.part())
			}
		}
		m := message(role, parts)
		if name := str(get(msg, "name")); name != "" {
			m = append(m, member{"name", name})
		}
		if text := reasoningText(msg); role == "assistant" && text != "" {
			out = append(out, reasoningMessage(text))
		}
		out = append(out, m)
	}
	return out
}

func responsesInput(input any, p *pacer) []any {
	if text, ok := input.(string); ok {
		return []any{message("user", []any{textPart(text)})}
	}
	out := []any{}
	for _, item := range list(input) {
		p.did(256)
		out = append(out, itemMessages(item)...)
	}
	return out
}

// itemMessages reads one Responses item, the same way whether OpenAI returned it or the app sends it
// back as history.
func itemMessages(item any) []any {
	kind := str(get(item, "type"))
	switch {
	case kind == "function_call":
		return []any{message("assistant", []any{toolCall{get(item, "call_id"), get(item, "name"), get(item, "arguments")}.part()})}
	case kind == "custom_tool_call":
		return []any{message("assistant", []any{toolCall{get(item, "call_id"), get(item, "name"), get(item, "input")}.part()})}
	case strings.HasSuffix(kind, "_call_output"):
		output := stripInlineMedia(get(item, "output"))
		if kind == "computer_call_output" {
			output = "[image omitted]"
		}
		return []any{message("tool", []any{object{{"type", "tool_call_response"}, {"id", get(item, "call_id")}, {"response", output}}})}
	case kind == "reasoning":
		var texts []string
		for _, part := range list(get(item, "summary")) {
			texts = append(texts, str(get(part, "text")))
		}
		if text := strings.Join(texts, " "); text != "" {
			return []any{reasoningMessage(text)}
		}
		return nil
	case kind == "" || kind == "message" || get(item, "role") != nil:
		role := get(item, "role")
		if role == nil {
			role = "user"
		}
		return []any{message(role, contentParts(get(item, "content")))}
	case strings.HasSuffix(kind, "_call"):
		return []any{message("assistant", builtinParts(kind, item))}
	}
	return []any{message("assistant", []any{object{{"type", kind}}})}
}

// builtinParts reads a tool that ran inside OpenAI: the call and, when it is there, its result.
func builtinParts(kind string, item any) []any {
	name := strings.TrimSuffix(kind, "_call")
	id := get(item, "call_id")
	if id == nil {
		id = get(item, "id")
	}
	var args, result any
	failed := false
	switch kind {
	case "web_search_call": // the query is the argument, the sources are the result
		action, _ := get(item, "action").(object)
		if sources := list(action.get("sources")); len(sources) > 0 {
			result = sources
		}
		search := action.get("query") != nil && (action.get("type") == nil || action.get("type") == "search")
		var rest object
		for _, m := range action {
			if m.key != "sources" && (!search || (m.key == "query" || m.key == "queries") && m.value != nil) {
				rest = append(rest, m)
			}
		}
		if rest != nil {
			args = rest
		}
	case "file_search_call":
		args, result = get(item, "queries"), get(item, "results")
	case "code_interpreter_call":
		args, result = get(item, "code"), get(item, "outputs")
	case "image_generation_call":
		if data := str(get(item, "result")); data != "" {
			result = media{kind: "image", data: data}.part().get("content")
		}
	case "mcp_call":
		if n := str(get(item, "name")); n != "" {
			name = n
		}
		args, result = get(item, "arguments"), get(item, "output")
		if e := get(item, "error"); result == nil && e != nil {
			result, failed = e, true
		}
	default:
		args = get(item, "action")
	}
	text := "{}"
	if s, ok := args.(string); ok {
		text = s
	} else if args != nil {
		text = string(appendJSON(nil, args, nil))
	}
	parts := []any{toolCall{id, name, text}.part()}
	if result != nil {
		response := object{{"type", "tool_call_response"}, {"id", id}, {"response", stripInlineMedia(result)}}
		if failed {
			response = append(response, member{"is_error", true})
		}
		parts = append(parts, response)
	}
	return parts
}

// ---- reply

// slot is one choice of a streamed chat reply.
type slot struct {
	text, reasoning, details, refusal strings.Builder
	notes                             []any
	calls                             map[int]*streamedCall
	finish                            any
}

type streamedCall struct {
	id, name  any
	arguments strings.Builder
}

// reply rebuilds an answer from a whole body or from stream events.
type reply struct {
	api        api
	id, model  string
	usage      any
	choices    map[int]*slot
	whole      any // a complete body, or the response inside the last Responses event
	items      []any
	text       strings.Builder
	errMessage string
}

func (r *reply) complete(body any) { r.whole = body }

func index(v any) int {
	n, _ := num(get(v, "index"))
	return int(n)
}

func (r *reply) observe(event any) {
	if r.api == apiOpenAIResponses {
		switch str(get(event, "type")) {
		case "response.created", "response.in_progress":
			r.id, r.model = str(get(event, "response", "id")), str(get(event, "response", "model"))
		case "response.output_text.delta":
			r.text.WriteString(str(get(event, "delta")))
		case "response.output_item.done":
			r.items = append(r.items, get(event, "item"))
		case "response.completed", "response.incomplete", "response.failed":
			r.whole = get(event, "response")
		case "error":
			if r.errMessage = str(get(event, "message")); r.errMessage == "" {
				r.errMessage = "stream error"
			}
		}
		return
	}
	if e := get(event, "error"); e != nil {
		if r.errMessage = str(get(e, "message")); r.errMessage == "" {
			r.errMessage = "stream error"
		}
	}
	if r.id == "" {
		r.id = str(get(event, "id"))
	}
	if r.model == "" {
		r.model = str(get(event, "model"))
	}
	if u := get(event, "usage"); u != nil {
		r.usage = u
	} else if u := get(event, "x_groq", "usage"); u != nil {
		r.usage = u
	}
	for _, choice := range list(get(event, "choices")) {
		if r.choices == nil {
			r.choices = map[int]*slot{}
		}
		sl := r.choices[index(choice)]
		if sl == nil {
			sl = &slot{calls: map[int]*streamedCall{}}
			r.choices[index(choice)] = sl
		}
		delta := get(choice, "delta")
		sl.text.WriteString(str(get(delta, "content")))
		sl.reasoning.WriteString(str(get(delta, "reasoning_content")))
		sl.reasoning.WriteString(str(get(delta, "reasoning")))
		if d := get(delta, "reasoning_details"); d != nil {
			sl.details.WriteString(reasoningText(object{{"reasoning_details", d}}))
		}
		sl.refusal.WriteString(str(get(delta, "refusal")))
		sl.notes = append(sl.notes, list(get(delta, "annotations"))...)
		for _, c := range list(get(delta, "tool_calls")) {
			tc := sl.calls[index(c)]
			if tc == nil {
				tc = &streamedCall{}
				sl.calls[index(c)] = tc
			}
			if id := str(get(c, "id")); id != "" {
				tc.id = id
			}
			if name := str(get(c, "function", "name")); name != "" {
				tc.name = name
			}
			tc.arguments.WriteString(str(get(c, "function", "arguments")))
		}
		if reason := get(choice, "finish_reason"); reason != nil {
			sl.finish = reason
		}
	}
}

func (r *reply) result() result {
	if r.api == apiOpenAIResponses {
		return r.responses()
	}
	out := result{id: r.id, model: r.model, usage: openAIUsage(r.usage), errType: "APIError", err: r.errMessage}
	add := func(reasoning string, parts []any, calls []toolCall, refusal string, finish any) {
		if refusal != "" {
			parts = append(parts, object{{"type", "refusal"}, {"content", refusal}})
		}
		for _, c := range calls {
			parts = append(parts, c.part())
		}
		if reasoning != "" {
			out.messages = append(out.messages, reasoningMessage(reasoning))
		}
		out.messages = append(out.messages, append(message("assistant", parts), member{"finish_reason", finish}))
		out.calls = append(out.calls, calls...)
		if reason := str(finish); reason != "" {
			out.reasons = append(out.reasons, reason)
		}
	}
	if r.whole != nil {
		out.id, out.model, out.usage = str(get(r.whole, "id")), str(get(r.whole, "model")), openAIUsage(get(r.whole, "usage"))
		for _, choice := range list(get(r.whole, "choices")) {
			msg := get(choice, "message")
			add(reasoningText(msg), chatParts(get(msg, "content"), get(msg, "annotations")), chatToolCalls(msg),
				str(get(msg, "refusal")), get(choice, "finish_reason"))
		}
		return out
	}
	for _, i := range sortedKeys(r.choices) {
		sl := r.choices[i]
		var content any
		if sl.text.Len() > 0 {
			content = sl.text.String()
		}
		var calls []toolCall
		for _, j := range sortedKeys(sl.calls) {
			c := sl.calls[j]
			calls = append(calls, toolCall{c.id, c.name, c.arguments.String()})
		}
		reasoning := sl.reasoning.String()
		if reasoning == "" {
			reasoning = sl.details.String()
		}
		add(reasoning, chatParts(content, sl.notes), calls, sl.refusal.String(), sl.finish)
	}
	return out
}

func (r *reply) responses() result {
	out := result{id: r.id, model: r.model, err: r.errMessage}
	items, reason := r.items, "incomplete"
	if r.whole != nil {
		out.id, out.model, out.usage = str(get(r.whole, "id")), str(get(r.whole, "model")), openAIUsage(get(r.whole, "usage"))
		items = list(get(r.whole, "output"))
		reason = str(get(r.whole, "incomplete_details", "reason"))
		if reason == "" {
			reason = str(get(r.whole, "status"))
		}
		if get(r.whole, "status") == "failed" {
			if out.errType = str(get(r.whole, "error", "code")); out.errType == "" {
				out.errType = "response_failed"
			}
			if out.err = str(get(r.whole, "error", "message")); out.err == "" {
				out.err = "response failed"
			}
		}
	}
	for _, item := range items {
		out.messages = append(out.messages, itemMessages(item)...)
	}
	if len(items) == 0 && r.text.Len() > 0 {
		out.messages = []any{message("assistant", []any{textPart(r.text.String())})}
	}
	for _, m := range out.messages {
		for _, part := range list(get(m, "parts")) {
			if get(part, "type") == "tool_call" {
				out.calls = append(out.calls, toolCall{get(part, "id"), get(part, "name"), get(part, "arguments")})
			}
		}
	}
	if reason != "" { // the finish reason goes on the last message
		out.reasons = []string{reason}
		if len(out.messages) == 0 {
			out.messages = []any{message("assistant", []any{})}
		}
		last := len(out.messages) - 1
		out.messages[last] = append(out.messages[last].(object), member{"finish_reason", reason})
	}
	return out
}

func openAIUsage(u any) usage {
	first := func(paths ...[]string) *int64 {
		for _, path := range paths {
			if n, ok := num(get(u, path...)); ok {
				i := int64(n)
				return &i
			}
		}
		return nil
	}
	return usage{
		input:     first([]string{"prompt_tokens"}, []string{"input_tokens"}),
		output:    first([]string{"completion_tokens"}, []string{"output_tokens"}),
		cacheRead: first([]string{"prompt_tokens_details", "cached_tokens"}, []string{"input_tokens_details", "cached_tokens"}),
		reasoning: first([]string{"completion_tokens_details", "reasoning_tokens"}, []string{"output_tokens_details", "reasoning_tokens"}),
	}
}
