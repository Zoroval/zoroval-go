package zoroval

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
)

func TestIgnoreSuppressesCaptureAndObservations(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	c := active.Load()
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})

	// Verify capture copies zero body bytes and leaves request untouched when ignored.
	var seen *http.Request
	tr := Transport(roundTrip(func(r *http.Request) (*http.Response, error) {
		seen = r
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(chatReply))}, nil
	}))
	ignored := Ignore(context.Background())
	req, err := http.NewRequestWithContext(ignored, "POST", url+"/v1/chat/completions", strings.NewReader(`{"model":"ignored-bare","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if seen != req {
		t.Error("expected ignored request to pass through untouched without wrapping")
	}
	if used := c.budget.used.Load(); used != 0 {
		t.Errorf("expected zero capture bytes for ignored request, got %d", used)
	}

	// Observations on an ignored context outside a conversation are inert.
	_, obs := StartTurn(ignored, "ignored turn")
	obs.SetOutput("noop")
	obs.End()
	_, trObs := StartTrace(ignored, "ignored trace")
	trObs.End()
	_, stObs := StartStep(ignored, "ignored step")
	stObs.End()
	_, tlObs := StartTool(ignored, "ignored tool", "{}")
	tlObs.End()

	// Ignore is sticky: Conversation and StartTurn called afterwards still suppress tracing.
	stickyCtx := Conversation(ignored, "chat-after-ignore", User("u1"))
	stickyCtx, stickyTurn := StartTurn(stickyCtx, "sticky turn")
	hc := &http.Client{Transport: Transport(nil)}
	_, err = post(t, hc, stickyCtx, url+"/v1/chat/completions", `{"model":"ignored-sticky","messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	stickyTurn.End()

	// Ignore takes precedence over an active Conversation and StartTurn.
	chatCtx := Conversation(context.Background(), "chat-live", User("u1"))
	chatCtx, turn := StartTurn(chatCtx, "hello")
	_, err = post(t, hc, chatCtx, url+"/v1/chat/completions", `{"model":"kept-in-chat","messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatal(err)
	}

	insideIgnored := Ignore(chatCtx)
	insideIgnored, childTurn := StartTurn(insideIgnored, "ignored child turn")
	_, childStep := StartStep(insideIgnored, "ignored child step")
	_, childTool := StartTool(insideIgnored, "ignored child tool", "{}")
	_, err = post(t, hc, insideIgnored, url+"/v1/chat/completions", `{"model":"ignored-in-chat","messages":[{"role":"user","content":"title"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	childTool.End()
	childStep.End()
	childTurn.End()

	// Ignore(context.WithoutCancel(ctx)) cleanly suppresses background helpers spawned from a chat.
	bgParent, cancel := context.WithCancel(chatCtx)
	bgCtx := Ignore(context.WithoutCancel(bgParent))
	cancel()
	if bgCtx.Err() != nil {
		t.Fatalf("expected WithoutCancel context to stay live, got %v", bgCtx.Err())
	}
	_, err = post(t, hc, bgCtx, url+"/v1/chat/completions", `{"model":"ignored-bg","messages":[{"role":"user","content":"summary"}]}`)
	if err != nil {
		t.Fatal(err)
	}

	// Ignore(nil) does not panic and returns an ignored context.
	var nilCtx context.Context
	_, nilObs := StartTrace(Ignore(nilCtx), "ignored-nil")
	nilObs.End()

	turn.SetOutput("done")
	turn.End()
	flushNow(t)

	g.mu.Lock()
	names := make([]string, 0, len(g.spans))
	for _, s := range g.spans {
		names = append(names, s.name)
	}
	g.mu.Unlock()
	if len(names) != 2 {
		t.Fatalf("expected only turn and kept-in-chat spans, got %v", names)
	}
	g.named(t, "turn")
	g.named(t, "chat kept-in-chat")
	if s := Status(); s.Sent != 2 || s.Dropped != 0 || s.Waiting != 0 || s.SkippedUngrouped != 0 {
		t.Errorf("unexpected stats: %+v", s)
	}
}

func TestCaptureUngroupedEnvConfig(t *testing.T) {
	t.Setenv("ZOROVAL_INGEST_KEY", testKey)
	t.Setenv("ZOROVAL_CAPTURE_UNGROUPED", "")

	if !resolve(nil).captureUngrouped {
		t.Fatal("captureUngrouped must default to true")
	}
	for _, v := range []string{"0", "false", "FALSE", "no", "No", "off", " OFF "} {
		t.Setenv("ZOROVAL_CAPTURE_UNGROUPED", v)
		if resolve(nil).captureUngrouped {
			t.Errorf("ZOROVAL_CAPTURE_UNGROUPED=%q: expected false", v)
		}
	}
	for _, v := range []string{"", "1", "true", "yes", "on", "maybe"} {
		t.Setenv("ZOROVAL_CAPTURE_UNGROUPED", v)
		if !resolve(nil).captureUngrouped {
			t.Errorf("ZOROVAL_CAPTURE_UNGROUPED=%q: expected true", v)
		}
	}
	t.Setenv("ZOROVAL_CAPTURE_UNGROUPED", "false")
	if !resolve([]Option{WithCaptureUngrouped(true)}).captureUngrouped {
		t.Error("WithCaptureUngrouped(true) must override env")
	}
	t.Setenv("ZOROVAL_CAPTURE_UNGROUPED", "true")
	if resolve([]Option{WithCaptureUngrouped(false)}).captureUngrouped {
		t.Error("WithCaptureUngrouped(false) must override env")
	}
}

func TestCaptureUngroupedDefaultTrueKeepsBareCalls(t *testing.T) {
	t.Setenv("ZOROVAL_CAPTURE_UNGROUPED", "")
	g := newGateway(t)
	begin(t, g.URL)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})
	hc := &http.Client{Transport: Transport(nil)}
	_, err := post(t, hc, context.Background(), url+"/v1/chat/completions", `{"model":"bare-default","messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	flushNow(t)
	g.named(t, "chat bare-default")
	if s := Status(); s.Sent != 1 || s.SkippedUngrouped != 0 {
		t.Errorf("unexpected stats: %+v", s)
	}
}

func TestCaptureUngroupedFalseStrictMode(t *testing.T) {
	t.Setenv("ZOROVAL_CAPTURE_UNGROUPED", "")
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	g := newGateway(t)
	begin(t, g.URL, WithCaptureUngrouped(false))
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})
	hc := &http.Client{Transport: Transport(nil)}

	// Bare calls across providers must be skipped and increment SkippedUngrouped.
	bareCalls := []struct {
		path string
		body string
	}{
		{"/v1/chat/completions", `{"model":"skip-openai-chat","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"model":"skip-openai-resp","input":"hi"}`},
		{"/v1/responses", `{"model":"skip-openai-ws","input":"hi","conversation":"   ","previous_response_id":"  "}`},
		{"/v1/messages", `{"model":"skip-anthropic","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1beta/models/skip-gemini:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	}
	for _, tc := range bareCalls {
		if _, err := post(t, hc, context.Background(), url+tc.path, tc.body); err != nil {
			t.Fatal(err)
		}
	}

	// Non-model POST / invalid JSON must not increment SkippedUngrouped.
	if _, err := post(t, hc, context.Background(), url+"/v1/chat/completions", `not-json`); err != nil {
		t.Fatal(err)
	}
	if _, err := post(t, hc, context.Background(), url+"/v1/chat/completions", `{"model":"not-chat"}`); err != nil {
		t.Fatal(err)
	}

	// Scoped calls must all be kept.
	convCtx := Conversation(context.Background(), "chat-1")
	if _, err := post(t, hc, convCtx, url+"/v1/chat/completions", `{"model":"keep-conversation","messages":[{"role":"user","content":"hi"}]}`); err != nil {
		t.Fatal(err)
	}

	turnCtx, turn := StartTurn(context.Background(), "turn")
	if _, err := post(t, hc, turnCtx, url+"/v1/chat/completions", `{"model":"keep-turn","messages":[{"role":"user","content":"hi"}]}`); err != nil {
		t.Fatal(err)
	}
	turn.End()

	traceCtx, tr := StartTrace(context.Background(), "job")
	if _, err := post(t, hc, traceCtx, url+"/v1/chat/completions", `{"model":"keep-trace","messages":[{"role":"user","content":"hi"}]}`); err != nil {
		t.Fatal(err)
	}
	stepCtx, step := StartStep(traceCtx, "search")
	if _, err := post(t, hc, stepCtx, url+"/v1/chat/completions", `{"model":"keep-step","messages":[{"role":"user","content":"hi"}]}`); err != nil {
		t.Fatal(err)
	}
	step.End()
	toolCtx, tool := StartTool(traceCtx, "lookup", "{}")
	if _, err := post(t, hc, toolCtx, url+"/v1/chat/completions", `{"model":"keep-tool","messages":[{"role":"user","content":"hi"}]}`); err != nil {
		t.Fatal(err)
	}
	tool.End()
	tr.End()

	// OpenAI Responses API grouping fields must be kept even with no Conversation or parent span.
	if _, err := post(t, hc, context.Background(), url+"/v1/responses", `{"model":"keep-prev-id","input":"hi","previous_response_id":"resp_1"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := post(t, hc, context.Background(), url+"/v1/responses", `{"model":"keep-conv-str","input":"hi","conversation":"conv_1"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := post(t, hc, context.Background(), url+"/v1/responses", `{"model":"keep-conv-obj","input":"hi","conversation":{"id":"conv_2"}}`); err != nil {
		t.Fatal(err)
	}

	flushNow(t)

	for _, name := range []string{
		"chat keep-conversation",
		"chat keep-turn",
		"chat keep-trace",
		"chat keep-step",
		"chat keep-tool",
		"chat keep-prev-id",
		"chat keep-conv-str",
		"chat keep-conv-obj",
		"turn",
		"job",
		"search",
		"execute_tool lookup",
	} {
		g.named(t, name)
	}
	g.mu.Lock()
	for _, s := range g.spans {
		if strings.HasPrefix(s.name, "chat skip-") {
			t.Errorf("bare call was not skipped: %s", s.name)
		}
	}
	g.mu.Unlock()

	if s := Status(); s.Sent != 12 || s.Dropped != 0 || s.Waiting != 0 || s.SkippedUngrouped != int64(len(bareCalls)) {
		t.Errorf("unexpected stats: %+v (want sent=12, skipped=%d)", s, len(bareCalls))
	}
	if count := strings.Count(logBuf.String(), "skipped an ungrouped model call"); count != 1 {
		t.Errorf("expected one-time skip warning exactly once, got %d in %q", count, logBuf.String())
	}

	// SkippedUngrouped must survive Shutdown.
	if err := Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := Status(); s.Enabled || s.SkippedUngrouped != int64(len(bareCalls)) {
		t.Errorf("final stats lost SkippedUngrouped after Shutdown: %+v", s)
	}
}

func TestCaptureUngroupedFalseOversizedRequest(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL, WithCaptureUngrouped(false))
	active.Load().cfg.maxCallBytes = 64
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})
	hc := &http.Client{Transport: Transport(nil)}
	bigBody := `{"model":"big","messages":[{"role":"user","content":"` + strings.Repeat("x", 200) + `"}]}`

	// Bare oversized request is skipped without incrementing Trimmed.
	if _, err := post(t, hc, context.Background(), url+"/v1/chat/completions", bigBody); err != nil {
		t.Fatal(err)
	}
	// Scoped oversized request is still recorded and trimmed.
	if _, err := post(t, hc, Conversation(context.Background(), "chat-big"), url+"/v1/chat/completions", bigBody); err != nil {
		t.Fatal(err)
	}
	flushNow(t)
	if s := Status(); s.Sent != 1 || s.SkippedUngrouped != 1 || s.Trimmed != 1 || s.Dropped != 0 {
		t.Errorf("unexpected stats: %+v", s)
	}
}
