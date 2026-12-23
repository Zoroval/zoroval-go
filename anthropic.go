package zoroval

import "strings"

// Reading Anthropic Messages calls, streamed or not, with thinking, server tools and citations.

var anthropicParams = [][2]string{
	{"temperature", "gen_ai.request.temperature"}, {"top_p", "gen_ai.request.top_p"},
	{"top_k", "gen_ai.request.top_k"}, {"max_tokens", "gen_ai.request.max_tokens"},
}

type anthropicReply struct {
	id, model, stop, failure string
	blocks                   map[int]*block
	tokens                   object // the last value of each count
	whole                    any
}

// block is one content block of a streamed reply.
type block struct {
	start          object
	text, thinking strings.Builder
	input          strings.Builder
	citations      []any
}

func (r *anthropicReply) accepts(body any) bool { return list(get(body, "messages")) != nil }

func (r *anthropicReply) request(s *span, body any, p *pacer) {
	s.model(str(get(body, "model")))
	s.set("gen_ai.request.stream", isTrue(get(body, "stream")))
	s.params(body, anthropicParams, get(body, "stop_sequences"))
	s.setUser(str(get(body, "metadata", "user_id")))
	limit := s.client.cfg.maxContentBytes * 2 / 3
	if parts := blockParts(get(body, "system")); len(parts) > 0 {
		s.content("gen_ai.system_instructions", parts, limit, p)
	}
	messages := []any{}
	for _, m := range list(get(body, "messages")) {
		p.did(256)
		messages = append(messages, message(get(m, "role"), blockParts(get(m, "content"))))
	}
	s.content("gen_ai.input.messages", messages, limit, p)
	if tools := list(get(body, "tools")); len(tools) > 0 {
		s.content("gen_ai.tool.definitions", tools, limit/4, p)
	}
}

func jsonText(v any) string {
	if text, ok := v.(string); ok {
		return text
	}
	if v == nil {
		return "{}"
	}
	return string(appendJSON(nil, v, nil))
}

func anthropicCall(b any) toolCall {
	return toolCall{get(b, "id"), get(b, "name"), jsonText(get(b, "input"))}
}

func blockParts(content any) []any {
	if text, ok := content.(string); ok {
		return []any{textPart(text)}
	}
	parts := []any{}
	for _, b := range list(content) {
		kind := str(get(b, "type"))
		switch {
		case kind == "text":
			part := textPart(get(b, "text"))
			if c := list(get(b, "citations")); len(c) > 0 {
				part = append(part, member{"citations", stripInlineMedia(c)})
			}
			parts = append(parts, part)
		case kind == "tool_use", strings.HasSuffix(kind, "_tool_use"):
			parts = append(parts, anthropicCall(b).part())
		case kind == "tool_result", strings.HasSuffix(kind, "_tool_result"):
			inner, server := get(b, "content"), kind != "tool_result"
			response := stripInlineMedia(inner)
			if l, ok := inner.([]any); ok && !server { // blocks from the app's own tool: one text
				var texts []string
				for _, item := range l {
					if t := str(get(item, "type")); t == "text" {
						texts = append(texts, str(get(item, "text")))
					} else {
						texts = append(texts, "["+t+" omitted]")
					}
				}
				response = strings.Join(texts, "\n")
			}
			part := object{{"type", "tool_call_response"}, {"id", get(b, "tool_use_id")}, {"response", response}}
			if isTrue(get(b, "is_error")) || server && strings.HasSuffix(str(get(inner, "type")), "_error") {
				part = append(part, member{"is_error", true})
			}
			parts = append(parts, part)
		case kind == "thinking":
			parts = append(parts, object{{"type", "reasoning"}, {"content", get(b, "thinking")}})
		case kind == "redacted_thinking":
			parts = append(parts, object{{"type", "reasoning"}, {"content", "[redacted]"}})
		case kind == "image", kind == "document":
			source := get(b, "source")
			parts = append(parts, media{kind: kind, uri: str(get(source, "url")), mime: str(get(source, "media_type")), data: str(get(source, "data"))}.part())
		case kind == "":
			parts = append(parts, object{{"type", "unknown"}})
		default:
			parts = append(parts, object{{"type", kind}})
		}
	}
	return parts
}

func (r *anthropicReply) complete(body any) { r.whole = body }

func (r *anthropicReply) count(u any) {
	o, _ := u.(object)
	for _, m := range o {
		if _, ok := m.value.(number); ok {
			r.tokens = append(object{m}, r.tokens...) // get finds the newest first
		}
	}
}

func (r *anthropicReply) observe(event any) {
	i := index(event)
	switch str(get(event, "type")) {
	case "message_start":
		m := get(event, "message")
		r.id, r.model = str(get(m, "id")), str(get(m, "model"))
		r.count(get(m, "usage"))
	case "content_block_start":
		start, _ := get(event, "content_block").(object)
		r.block(i).start = start
	case "content_block_delta":
		b, delta := r.block(i), get(event, "delta")
		b.text.WriteString(str(get(delta, "text")))
		b.thinking.WriteString(str(get(delta, "thinking")))
		b.input.WriteString(str(get(delta, "partial_json")))
		if c := get(delta, "citation"); c != nil {
			b.citations = append(b.citations, c)
		}
	case "message_delta":
		if stop := str(get(event, "delta", "stop_reason")); stop != "" {
			r.stop = stop
		}
		r.count(get(event, "usage"))
	case "error":
		if r.failure = str(get(event, "error", "message")); r.failure == "" {
			r.failure = "stream error"
		}
	}
}

func (r *anthropicReply) block(i int) *block {
	if r.blocks == nil {
		r.blocks = map[int]*block{}
	}
	if r.blocks[i] == nil {
		r.blocks[i] = &block{start: object{{"type", "text"}}}
	}
	return r.blocks[i]
}

// content is the block with its deltas put in.
func (b *block) content() object {
	out := object{}
	for _, m := range b.start {
		switch {
		case m.key == "text":
			m.value = str(m.value) + b.text.String()
		case m.key == "thinking":
			m.value = str(m.value) + b.thinking.String()
		case m.key == "input" && b.input.Len() > 0:
			m.value = b.input.String()
		case m.key == "citations" && len(b.citations) > 0:
			continue
		}
		out = append(out, m)
	}
	if out.get("type") == "text" && out.get("text") == nil {
		out = append(out, member{"text", b.text.String()})
	}
	if len(b.citations) > 0 {
		out = append(out, member{"citations", append(list(b.start.get("citations")), b.citations...)})
	}
	return out
}

func (r *anthropicReply) result() result {
	out := result{id: r.id, model: r.model, errType: "APIError", err: r.failure}
	var content any
	stop, tokens := r.stop, any(r.tokens)
	if r.whole != nil {
		out.id, out.model = str(get(r.whole, "id")), str(get(r.whole, "model"))
		content, stop, tokens = get(r.whole, "content"), str(get(r.whole, "stop_reason")), get(r.whole, "usage")
	} else {
		blocks := []any{}
		for _, i := range sortedKeys(r.blocks) {
			blocks = append(blocks, r.blocks[i].content())
		}
		content = blocks
	}
	if r.whole == nil && r.id == "" && len(r.blocks) == 0 {
		return out // nothing arrived
	}
	m := message("assistant", blockParts(content))
	if stop != "" {
		m, out.reasons = append(m, member{"finish_reason", stop}), []string{stop}
	}
	out.messages = []any{m}
	for _, b := range list(content) {
		if get(b, "type") == "tool_use" { // server tools run at Anthropic
			out.calls = append(out.calls, anthropicCall(b))
		}
	}
	count := func(key string) *int64 {
		if n, ok := num(get(tokens, key)); ok {
			i := int64(n)
			return &i
		}
		return nil
	}
	out.usage = usage{input: count("input_tokens"), output: count("output_tokens"),
		cacheRead: count("cache_read_input_tokens"), cacheWrite: count("cache_creation_input_tokens")}
	if out.usage.input != nil { // Anthropic counts only the uncached part; we report the whole prompt
		for _, cached := range []*int64{out.usage.cacheRead, out.usage.cacheWrite} {
			if cached != nil {
				*out.usage.input += *cached
			}
		}
	}
	return out
}
