package zoroval

import (
	"context"
	"encoding/binary"
	"math/rand/v2"
	"sync"
	"time"
)

type (
	traceID [16]byte
	spanID  [8]byte
)

func newSpanID() (id spanID) {
	binary.BigEndian.PutUint64(id[:], rand.Uint64()|1)
	return id
}

func newTraceID() (id traceID) {
	binary.BigEndian.PutUint64(id[:8], rand.Uint64())
	binary.BigEndian.PutUint64(id[8:], rand.Uint64()|1)
	return id
}

// conversationScope is set by Conversation and never changes afterwards.
type conversationScope struct {
	id, user string
	tags     []string
}

// spanContext is what a new span needs to know about where it runs.
type spanContext struct {
	conversation *conversationScope
	trace        traceID
	span         spanID
	skip         bool
}

func (s spanContext) hasParent() bool { return s.span != spanID{} }

type contextKey struct{}

func spanFrom(ctx context.Context) spanContext {
	s, _ := ctx.Value(contextKey{}).(spanContext)
	return s
}

// ConversationOption adds detail to a conversation.
type ConversationOption func(*conversationScope)

// User sets who the conversation is with.
func User(id string) ConversationOption { return func(s *conversationScope) { s.user = id } }

// Tags adds labels to every turn of the conversation.
func Tags(tags ...string) ConversationOption {
	return func(s *conversationScope) { s.tags = append(s.tags, tags...) }
}

// Ignore returns a context in which Zoroval tracing is suppressed for model calls and observations.
// The flag is sticky and takes precedence over any active Conversation or parent span on ctx.
func Ignore(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	s := spanFrom(ctx)
	if s.skip {
		return ctx
	}
	s.skip = true
	return context.WithValue(ctx, contextKey{}, s)
}

// Conversation returns a context in which every turn and model call joins one conversation. Pass the
// returned context to the model call.
func Conversation(ctx context.Context, id string, opts ...ConversationOption) context.Context {
	if active.Load() == nil || id == "" {
		return ctx
	}
	s := spanFrom(ctx)
	if s.skip {
		return ctx
	}
	scope := &conversationScope{id: id}
	for _, opt := range opts {
		opt(scope)
	}
	s.conversation = scope
	return context.WithValue(ctx, contextKey{}, s)
}

// Observation is one open turn, trace, step or tool run. All methods are safe to call from several goroutines, after
// End, and when tracing is off.
type Observation struct {
	client *client
	kind   string // "turn", "trace", "step" or "tool"
	callID string // tools: the model's id for this run, when the app gave it
	name   string
	self   spanContext
	parent spanID
	start  time.Time

	mu       sync.Mutex
	done     bool
	end      time.Time
	input    string
	output   string
	err      string
	metadata map[string]string
}

// StartTurn starts one user turn. Pass the returned context to the model calls of the turn, and call
// End when the answer is ready.
func StartTurn(ctx context.Context, input string) (context.Context, *Observation) {
	return start(ctx, "turn", "turn", input)
}

// StartTrace starts one run of an agent or job that is not a chat.
func StartTrace(ctx context.Context, name string) (context.Context, *Observation) {
	return start(ctx, "trace", name, "")
}

// StartStep starts one piece of work inside a turn or trace, such as a search in your own data.
func StartStep(ctx context.Context, name string) (context.Context, *Observation) {
	return start(ctx, "step", name, "")
}

// ToolOption adds detail to a tool run.
type ToolOption func(*Observation)

// ToolCallID says which of the model's tool calls this run answers. Without it the run is matched by name
// and arguments.
func ToolCallID(id string) ToolOption { return func(o *Observation) { o.callID = id } }

// StartTool starts one run of a tool. arguments is the JSON text the model sent. Set the result with
// SetOutput.
func StartTool(ctx context.Context, name, arguments string, opts ...ToolOption) (context.Context, *Observation) {
	ctx, o := start(ctx, "tool", name, arguments)
	for _, opt := range opts {
		o.set(func() { opt(o) })
	}
	return ctx, o
}

func start(ctx context.Context, kind, name, input string) (context.Context, *Observation) {
	c := active.Load()
	if c == nil || spanFrom(ctx).skip {
		return ctx, &Observation{done: true}
	}
	s := spanFrom(ctx)
	if kind == "trace" && s.conversation != nil {
		kind = "turn"
	}
	o := &Observation{client: c, kind: kind, name: name, parent: s.span, start: time.Now(), input: input}
	if !s.hasParent() {
		s.trace = newTraceID()
	}
	s.span = newSpanID()
	o.self = s
	return context.WithValue(ctx, contextKey{}, s), o
}

func (o *Observation) set(fn func()) {
	o.mu.Lock()
	if !o.done {
		fn()
	}
	o.mu.Unlock()
}

// SetInput sets what the user sent.
func (o *Observation) SetInput(text string) { o.set(func() { o.input = text }) }

// SetOutput sets the answer.
func (o *Observation) SetOutput(text string) { o.set(func() { o.output = text }) }

// SetMetadata adds one detail.
func (o *Observation) SetMetadata(key, value string) {
	o.set(func() {
		if o.metadata == nil {
			o.metadata = map[string]string{}
		}
		o.metadata[key] = value
	})
}

// SetError marks the turn as failed. A nil error does nothing.
func (o *Observation) SetError(err error) {
	if err != nil {
		o.set(func() { o.err = err.Error() })
	}
}

// End finishes the turn. Only the first call counts.
func (o *Observation) End() {
	o.mu.Lock()
	if o.done {
		o.mu.Unlock()
		return
	}
	o.done, o.end = true, time.Now()
	o.mu.Unlock()
	o.client.submit(record{obs: o}) // nothing writes to o after done
}
