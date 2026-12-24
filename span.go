package zoroval

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	kindInternal = 1
	kindClient   = 3

	maxConversationID = 256
	maxTags           = 64
	maxTagRunes       = 128
	maxErrorBytes     = 32 << 10
)

type attribute struct {
	key   string
	value any // string, int64, float64, bool or []string
}

// span is one finished span, ready to encode. Worker only.
type span struct {
	client       *client
	trace        traceID
	id, parent   spanID
	conversation string
	name         string
	kind         int
	start, end   time.Time
	attrs        []byte // encoded attributes; the buffer belongs to the client
	failed       bool
	message      string
	exception    [2]string // type and message
	room         int       // bytes of content this span may still carry
	truncated    int
	redacted     bool
	userSet      bool
}

func (s *span) set(key string, value any) { s.put(key, value, nil) }

func (s *span) put(key string, value any, p *pacer) {
	if len(s.attrs) > 0 {
		s.attrs = append(s.attrs, ',')
	}
	s.attrs = appendAttribute(s.attrs, attribute{key, value}, p)
}

// content sets a content attribute: redacted, capped, as JSON text.
func (s *span) content(key string, v any, limit int, p *pacer) {
	v, changed, ok := s.client.cfg.redact(v, p)
	s.redacted = s.redacted || changed
	if !ok {
		s.client.logOnce("redact", "zoroval: redaction failed on a field; the field was not sent.")
		return
	}
	text, cut := fit(s.client.text, v, min(limit, s.room), p)
	s.room = max(s.room-len(text), 256)
	s.client.text = text
	s.truncated += cut
	s.put(key, view(text), p)
}

func (s *span) fail(errType, message string, p *pacer) {
	message = cut(message, maxErrorBytes)
	if v, changed, ok := s.client.cfg.redact(message, p); ok {
		message = str(v)
		s.redacted = s.redacted || changed
	} else {
		message = "[not sent: redaction failed]"
	}
	s.failed, s.message, s.exception = true, message, [2]string{errType, message}
	if errType != "" {
		s.message = errType + ": " + message
		s.set("error.type", errType)
	}
}

func cut(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func conversationID(id string) string {
	if utf8.RuneCountInString(id) > maxConversationID { // cutting would join different chats
		sum := sha256.Sum256([]byte(id))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return id
}

func (c *config) formatUserID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !c.hashUserID || isHashedUserID(trimmed) {
		return trimmed
	}
	salt := c.userIDSalt
	if salt == "" {
		salt = defaultUserIDSalt
	}
	mac := hmac.New(sha256.New, []byte(salt))
	_, _ = mac.Write([]byte(trimmed))
	return "u_" + hex.EncodeToString(mac.Sum(nil))[:16]
}

func isHashedUserID(s string) bool {
	if len(s) != 18 || !strings.HasPrefix(s, "u_") {
		return false
	}
	for i := 2; i < len(s); i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}

func (s *span) setUser(raw string) {
	if s.userSet {
		return
	}
	if user := s.client.cfg.formatUserID(raw); user != "" {
		s.userSet = true
		s.set("zoroval.user.id", user)
		s.set("user.id", user)
	}
}

// newSpan starts a span with the attributes every span of its conversation carries.
func (c *client) newSpan(sc spanContext, name string, kind int, start, end time.Time) *span {
	s := &span{client: c, attrs: c.attrs[:0], room: c.cfg.maxContentBytes, trace: sc.trace, name: name, kind: kind, start: start, end: end}
	if sc.conversation != nil {
		s.conversation = conversationID(sc.conversation.id)
		s.set("zoroval.conversation.id", s.conversation)
		s.set("gen_ai.conversation.id", s.conversation)
	}
	if rk := c.effectiveRunKind(sc); rk != "" {
		s.set("zoroval.run.kind", rk)
	}
	return s
}

func (c *client) effectiveRunKind(sc spanContext) string {
	if sc.runKind != "" {
		return sc.runKind
	}
	if sc.conversation != nil && sc.conversation.runKind != "" {
		return sc.conversation.runKind
	}
	return c.cfg.runKind
}

// setRoot adds what only the top span of a turn carries.
func (s *span) setRoot(scope *conversationScope) {
	if scope == nil {
		return
	}
	s.setUser(scope.user)
	var tags []string
	for _, tag := range scope.tags {
		if r := []rune(tag); len(r) > maxTagRunes {
			tag = string(r[:maxTagRunes])
		}
		if tag != "" && len(tags) < maxTags {
			tags = append(tags, tag)
		}
	}
	if len(tags) > 0 {
		s.set("zoroval.tags", tags)
	}
}

// readObservation turns a finished turn, trace, step or tool run into its span.
func (c *client) readObservation(o *Observation, p *pacer) *span {
	name, input, output := o.name, "zoroval.input", "zoroval.output"
	if o.kind == "tool" {
		name, input, output = "execute_tool "+o.name, "gen_ai.tool.call.arguments", "gen_ai.tool.call.result"
	}
	s := c.newSpan(o.self, name, kindInternal, o.start, o.end)
	s.id, s.parent = o.self.span, o.parent
	s.set("zoroval.observation.type", o.kind)
	switch o.kind {
	case "tool":
		s.set("gen_ai.operation.name", "execute_tool")
		s.set("gen_ai.tool.name", o.name)
		s.set("gen_ai.tool.type", "function")
		if o.callID != "" {
			s.set("gen_ai.tool.call.id", o.callID)
		}
	case "turn", "trace":
		s.setRoot(o.self.conversation)
		s.set("zoroval.grouping", c.grouping(o))
	}
	limit := c.cfg.maxContentBytes / 3
	if o.input != "" {
		s.content(input, o.input, limit, p)
	}
	if o.output != "" {
		s.content(output, o.output, limit, p)
	}
	if len(o.metadata) > 0 {
		var m object
		for key, value := range o.metadata {
			m = append(m, member{key, value})
		}
		sort.Slice(m, func(i, j int) bool { return m[i].key < m[j].key })
		s.content("zoroval.metadata", m, c.cfg.maxMetadataBytes, p)
	}
	if o.err != "" {
		s.fail("", o.err, p)
	}
	return s
}

func (c *client) grouping(o *Observation) string {
	_, chained := c.chained[o.self.trace]
	delete(c.chained, o.self.trace)
	switch {
	case o.self.conversation != nil:
		return "explicit"
	case chained:
		return "response_chain"
	case o.kind == "trace":
		return "not_chat"
	}
	c.logOnce("ungrouped", "zoroval: a turn ran outside a conversation, so it becomes its own trace. "+
		"Use zoroval.Conversation(ctx, chatID) and pass the context on.")
	return "ungrouped"
}

// keep samples by conversation, with the same answer in every process and every Zoroval SDK.
func keep(s *span, rate float64) bool {
	if rate >= 1 {
		return true
	}
	if rate <= 0 {
		return false
	}
	key := "t:" + hex.EncodeToString(s.trace[:])
	if s.conversation != "" {
		key = "c:" + s.conversation
	}
	sum := sha256.Sum256([]byte(key))
	return float64(binary.BigEndian.Uint64(sum[:8])) < rate*math.MaxUint64
}

// encode writes the span as OTLP JSON.
func (s *span) encode(p *pacer) []byte {
	if s.redacted {
		s.set("zoroval.redacted", true)
	}
	if s.truncated > 0 {
		s.set("zoroval.truncated_bytes", int64(s.truncated))
	}
	s.client.attrs = s.attrs // keep the grown buffer for the next span
	b := s.client.out.buffer(len(s.attrs) + 2*len(s.message) + len(s.name) + 512)
	b = append(append(append(b, `{"traceId":"`...), hex.EncodeToString(s.trace[:])...), `","spanId":"`...)
	b = append(append(b, hex.EncodeToString(s.id[:])...), '"')
	if s.parent != (spanID{}) {
		b = append(append(append(b, `,"parentSpanId":"`...), hex.EncodeToString(s.parent[:])...), '"')
	}
	b = appendString(append(b, `,"name":`...), s.name, p)
	b = strconv.AppendInt(append(b, `,"kind":`...), int64(s.kind), 10)
	b = append(strconv.AppendInt(append(b, `,"startTimeUnixNano":"`...), s.start.UnixNano(), 10), '"')
	b = append(strconv.AppendInt(append(b, `,"endTimeUnixNano":"`...), s.end.UnixNano(), 10), '"')
	b = append(append(append(b, `,"attributes":[`...), s.attrs...), ']')
	if s.failed {
		if s.exception[0] != "" {
			b = strconv.AppendInt(append(b, `,"events":[{"timeUnixNano":"`...), s.end.UnixNano(), 10)
			b = appendAttributes(append(b, `","name":"exception","attributes":`...), []attribute{
				{"exception.type", s.exception[0]}, {"exception.message", s.exception[1]}}, p)
			b = append(b, `}]`...)
		}
		b = append(appendString(append(b, `,"status":{"code":2,"message":`...), s.message, p), '}')
	}
	return append(b, '}')
}

func appendAttributes(b []byte, attrs []attribute, p *pacer) []byte {
	b = append(b, '[')
	for i, a := range attrs {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendAttribute(b, a, p)
	}
	return append(b, ']')
}

func appendAttribute(b []byte, a attribute, p *pacer) []byte {
	b = appendString(append(b, `{"key":`...), a.key, p)
	b = append(b, `,"value":{`...)
	switch v := a.value.(type) {
	case string:
		b = appendString(append(b, `"stringValue":`...), v, p)
	case bool:
		b = strconv.AppendBool(append(b, `"boolValue":`...), v)
	case int64:
		b = append(strconv.AppendInt(append(b, `"intValue":"`...), v, 10), '"')
	case float64:
		b = strconv.AppendFloat(append(b, `"doubleValue":`...), v, 'g', -1, 64)
	case []string:
		b = append(b, `"arrayValue":{"values":[`...)
		for j, item := range v {
			if j > 0 {
				b = append(b, ',')
			}
			b = append(appendString(append(b, `{"stringValue":`...), item, p), '}')
		}
		b = append(b, `]}`...)
	}
	return append(b, `}}`...)
}
