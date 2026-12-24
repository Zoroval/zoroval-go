package zoroval

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"hash/maphash"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Turning a captured HTTP call into a span. What differs between providers is behind reader; adding a
// provider means one new reader and its path in routeOf. Worker only.

// reader understands one wire format. A new one is made for each call.
type reader interface {
	accepts(body any) bool // is this request a model call
	request(s *span, body any, p *pacer)
	observe(event any) // one event of a streamed reply
	complete(body any) // a whole reply
	result() result
}

func newReader(k *call) reader {
	switch k.api {
	case apiAnthropic:
		return &anthropicReply{}
	case apiGemini:
		return newGeminiReply(k.path)
	}
	return &reply{api: k.api}
}

func isScoped(parent spanContext, hasBodyGrouping bool) bool {
	return parent.conversation != nil || parent.hasParent() || hasBodyGrouping
}

func hasRequestGrouping(format api, body any) bool {
	if format != apiOpenAIResponses {
		return false
	}
	return strings.TrimSpace(str(get(body, "previous_response_id"))) != "" ||
		strings.TrimSpace(str(get(body, "conversation"))) != "" ||
		strings.TrimSpace(str(get(body, "conversation", "id"))) != ""
}

// readCall turns a captured HTTP call into its span. nil means it was not a model call.
func (c *client) readCall(k *call, p *pacer) *span {
	r := newReader(k)
	s := c.newSpan(k.parent, "chat", kindClient, k.start, k.end)
	s.id, s.parent = newSpanID(), k.parent.span
	if !k.parent.hasParent() {
		s.trace = newTraceID()
		s.setRoot(k.parent.conversation)
	} else if k.parent.conversation != nil && strings.TrimSpace(k.parent.conversation.user) != "" {
		s.userSet = true
	}
	s.set("gen_ai.operation.name", "chat")
	s.set("gen_ai.provider.name", providerOf(k.host, k.api))
	s.set("zoroval.observation.type", "generation")
	s.set("server.address", k.host)
	if port, err := strconv.ParseInt(k.port, 10, 64); err == nil {
		s.set("server.port", port)
	}

	if k.req.over {
		if !c.cfg.captureUngrouped && !isScoped(k.parent, false) {
			c.skipUngrouped()
			return nil
		}
		c.trimmed.Add(1)
		s.truncated++ // too large to keep: the call is recorded without its input
		s.set("gen_ai.request.model", "")
	} else {
		c.scratch = k.req.appendTo(c.scratch[:0], p)
		body, err := parseJSON(c.scratch, p)
		if err != nil || !r.accepts(body) {
			return nil
		}
		if !c.cfg.captureUngrouped && !isScoped(k.parent, hasRequestGrouping(k.api, body)) {
			c.skipUngrouped()
			return nil
		}
		if k.resp.over {
			c.trimmed.Add(1)
		}
		if k.attempt != "" { // the client library tries again on its own: see retries.go
			k.key = retryKey{k.parent.trace, k.parent.span, k.host, maphash.Bytes(hashSeed, c.scratch)}
			k.start = c.retries.earlier(c, k)
			s.start = k.start
		}
		r.request(s, body, p)
	}
	k.req.release()

	stream := strings.Contains(k.contentType, "text/event-stream")
	switch {
	case k.resp.over:
		s.truncated++
	case k.resp.size > 0:
		c.scratch = k.resp.appendTo(c.scratch[:0], p)
		data := c.scratch
		if strings.EqualFold(k.encoding, "gzip") {
			data = gunzip(data, c.cfg.maxCallBytes, p)
		}
		if k.status >= 400 {
			body, _ := parseJSON(data, p)
			s.fail(statusError(k.status), strings.TrimSpace(strconv.Itoa(k.status)+" "+str(get(body, "error", "message"))), p)
		} else if stream {
			events(data, p, r.observe)
			if !k.first.IsZero() {
				s.set("gen_ai.response.time_to_first_chunk", k.first.Sub(k.start).Seconds())
			}
		} else if body, err := parseJSON(data, p); err == nil {
			if l := list(body); len(l) > 0 { // a stream sent as one JSON array
				for _, event := range l {
					r.observe(event)
				}
			} else {
				r.complete(body)
			}
		}
	case k.status >= 400:
		s.fail(statusError(k.status), strconv.Itoa(k.status), p)
	}
	if k.err != "" && !s.failed {
		s.fail(k.errType, k.err, p)
	}
	if k.status > 0 && k.status < 400 {
		s.readReply(r.result(), p)
	}
	s.set("zoroval.sdk.overhead_us", k.own.Microseconds())
	return s
}

func gunzip(data []byte, limit int64, p *pacer) []byte {
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	var out bytes.Buffer
	for int64(out.Len()) < limit {
		if _, err := io.CopyN(&out, z, paceStride); err != nil {
			break
		}
		p.tick()
	}
	return out.Bytes()
}

// events reads server-sent events and gives each JSON payload to observe.
func events(data []byte, p *pacer, observe func(any)) {
	r := bufio.NewReader(bytes.NewReader(data))
	var payload []byte
	flush := func() {
		if len(payload) > 0 && !bytes.Equal(payload, []byte("[DONE]")) {
			if v, err := keepJSON(payload, p); err == nil { // the next event reuses payload
				observe(v)
			}
			p.tick()
		}
		payload = payload[:0]
	}
	for {
		line, err := r.ReadSlice('\n')
		var long []byte
		for err == bufio.ErrBufferFull {
			long = append(long, line...)
			line, err = r.ReadSlice('\n')
		}
		if long != nil {
			line = append(long, line...)
		}
		line = bytes.TrimRight(line, "\r\n")
		if text, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if len(payload) > 0 {
				payload = append(payload, '\n')
			}
			payload = append(payload, bytes.TrimPrefix(text, []byte(" "))...)
		} else if len(line) == 0 {
			flush()
		}
		if err != nil {
			flush()
			return
		}
	}
}

func statusError(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "BadRequestError"
	case http.StatusUnauthorized:
		return "AuthenticationError"
	case http.StatusForbidden:
		return "PermissionDeniedError"
	case http.StatusNotFound:
		return "NotFoundError"
	case http.StatusConflict:
		return "ConflictError"
	case http.StatusUnprocessableEntity:
		return "UnprocessableEntityError"
	case http.StatusTooManyRequests:
		return "RateLimitError"
	}
	if status >= 500 {
		return "InternalServerError"
	}
	return "APIError"
}

var hashSeed = maphash.MakeSeed()

var providerHosts = [][2]string{
	{"api.openai.com", "openai"}, {"openai.azure.com", "azure.ai.openai"}, {"services.ai.azure.com", "azure.ai.inference"},
	{"models.inference.ai.azure.com", "azure.ai.inference"}, {"api.anthropic.com", "anthropic"}, {"api.groq.com", "groq"},
	{"api.deepseek.com", "deepseek"}, {"openrouter.ai", "openrouter"}, {"api.mistral.ai", "mistral_ai"}, {"api.x.ai", "x_ai"},
	{"api.perplexity.ai", "perplexity"}, {"generativelanguage.googleapis.com", "gcp.gemini"},
	{"aiplatform.googleapis.com", "gcp.vertex_ai"}, {"api.together.xyz", "together_ai"}, {"api.together.ai", "together_ai"},
	{"api.fireworks.ai", "fireworks"}, {"api.cerebras.ai", "cerebras"}, {"api.cohere.ai", "cohere"}, {"api.cohere.com", "cohere"},
	{"dashscope.aliyuncs.com", "alibaba"}, {"dashscope-intl.aliyuncs.com", "alibaba"}, {"api.moonshot.ai", "moonshot"},
}

func providerOf(host string, format api) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if strings.HasPrefix(host, "bedrock") && (strings.HasSuffix(host, ".amazonaws.com") || strings.HasSuffix(host, ".api.aws")) {
		return "aws.bedrock"
	}
	for _, p := range providerHosts {
		if host == p[0] || strings.HasSuffix(host, "."+p[0]) {
			return p[1]
		}
	}
	if strings.Contains(host, "azure") {
		return "azure.ai.openai"
	}
	switch format { // a proxy or a test server: the format tells who made it
	case apiAnthropic:
		return "anthropic"
	case apiGemini:
		return "gcp.gemini"
	}
	return "openai"
}

func (s *span) model(name string) {
	s.name = strings.TrimSpace("chat " + name)
	s.set("gen_ai.request.model", name)
}

// params copies the number settings of a request, and where it should stop.
func (s *span) params(body any, names [][2]string, stop any) {
	for _, name := range names {
		if n, ok := get(body, name[0]).(number); ok {
			if i, err := strconv.ParseInt(string(n), 10, 64); err == nil {
				s.set(name[1], i)
			} else if f, ok := num(n); ok {
				s.set(name[1], f)
			}
		}
	}
	var all []string
	if text := str(stop); text != "" {
		all = []string{text}
	}
	for _, item := range list(stop) {
		all = append(all, str(item))
	}
	if len(all) > 0 {
		s.set("gen_ai.request.stop_sequences", all)
	}
}

func textPart(text any) object { return object{{"type", "text"}, {"content", text}} }

func message(role any, parts []any) object { return object{{"role", role}, {"parts", parts}} }

type toolCall struct{ id, name, arguments any }

func (t toolCall) part() object {
	return object{{"type", "tool_call"}, {"id", t.id}, {"name", t.name}, {"arguments", t.arguments}}
}

func reasoningMessage(text string) object {
	return message("assistant", []any{object{{"type", "reasoning"}, {"content", text}}})
}

func sortedKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}

// usage holds token counts; nil means the provider did not say.
type usage struct{ input, output, cacheRead, cacheWrite, reasoning *int64 }

type result struct {
	id, model    string
	reasons      []string
	messages     []any
	calls        []toolCall
	usage        usage
	errType, err string
}

func (s *span) readReply(r result, p *pacer) {
	if r.id != "" {
		s.set("gen_ai.response.id", r.id)
	}
	if r.model != "" {
		s.set("gen_ai.response.model", r.model)
	}
	if len(r.reasons) > 0 {
		s.set("gen_ai.response.finish_reasons", r.reasons)
	}
	for _, u := range []struct {
		name     string
		tokens   *int64
		skipZero bool
	}{
		{"input_tokens", r.usage.input, false}, {"output_tokens", r.usage.output, false},
		{"cache_read.input_tokens", r.usage.cacheRead, true}, {"cache_creation.input_tokens", r.usage.cacheWrite, true},
		{"reasoning.output_tokens", r.usage.reasoning, true},
	} {
		if u.tokens != nil && (*u.tokens > 0 || !u.skipZero) {
			s.set("gen_ai.usage."+u.name, *u.tokens)
		}
	}
	limit := s.client.cfg.maxContentBytes / 3
	if len(r.messages) > 0 {
		s.content("gen_ai.output.messages", r.messages, limit, p)
	}
	if len(r.calls) > 0 {
		s.client.tools.ask(s, r.calls)
		var calls []any
		for _, c := range r.calls {
			o := object{{"id", c.id}, {"name", c.name}}
			if c.arguments != nil {
				o = append(o, member{"arguments", c.arguments})
			}
			calls = append(calls, o)
		}
		s.content("zoroval.tool_calls", calls, limit, p)
	}
	if r.err != "" && !s.failed {
		s.fail(r.errType, r.err, p)
	}
}
