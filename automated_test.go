package zoroval

import (
	"context"
	"io"
	"net/http"
	"testing"
)

func TestWithRunKindNormalizationAndDefault(t *testing.T) {
	t.Setenv("ZOROVAL_INGEST_KEY", testKey)

	for _, in := range []string{"automated", "AUTOMATED", " scheduled ", "Scheduled", "test", "TeSt"} {
		cfg := resolve([]Option{WithRunKind(in)})
		if cfg.runKind != "automated" {
			t.Errorf("WithRunKind(%q) = %q, want %q", in, cfg.runKind, "automated")
		}
	}
	for _, in := range []string{"", "   ", "unknown", "live", "production"} {
		cfg := resolve([]Option{WithRunKind(in)})
		if cfg.runKind != "" {
			t.Errorf("WithRunKind(%q) = %q, want empty", in, cfg.runKind)
		}
	}
	// Later unknown value clears an earlier valid default.
	if got := resolve([]Option{WithRunKind("automated"), WithRunKind("unknown")}).runKind; got != "" {
		t.Errorf("expected later unknown WithRunKind to clear runKind, got %q", got)
	}
}

func TestWithRunKindEmitsAttributeWithoutTestFlag(t *testing.T) {
	cases := []struct {
		name string
		kind string
		want any
	}{
		{name: "automated", kind: "automated", want: "automated"},
		{name: "scheduled", kind: " Scheduled ", want: "automated"},
		{name: "test", kind: "TEST", want: "automated"},
		{name: "unknown ignored", kind: "cron", want: nil},
		{name: "empty ignored", kind: "", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newGateway(t)
			begin(t, g.URL, WithRunKind(tc.kind))
			url := provider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, chatReply)
			})
			hc := &http.Client{Transport: Transport(nil)}
			ctx, tr := StartTrace(context.Background(), "nightly-job")
			stepCtx, step := StartStep(ctx, "fetch")
			if _, err := post(t, hc, stepCtx, url+"/v1/chat/completions", `{"model":"job-model","messages":[{"role":"user","content":"run"}]}`); err != nil {
				t.Fatal(err)
			}
			step.End()
			tr.End()
			flushNow(t)

			for _, name := range []string{"nightly-job", "fetch", "chat job-model"} {
				attrs := g.named(t, name).attrs
				if got := attrs["zoroval.run.kind"]; got != tc.want {
					t.Errorf("%s zoroval.run.kind = %v, want %v", name, got, tc.want)
				}
				if _, exists := attrs["zoroval.test"]; exists {
					t.Errorf("%s must not set zoroval.test, got %v", name, attrs["zoroval.test"])
				}
			}
		})
	}
}

func TestAutomatedAndScheduledContextPropagation(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})
	hc := &http.Client{Transport: Transport(nil)}

	// Live user conversation stays unmarked.
	liveCtx := Conversation(context.Background(), "chat-live", User("u1"), Tags("billing"))
	liveCtx, liveTurn := StartTurn(liveCtx, "hi")
	if _, err := post(t, hc, liveCtx, url+"/v1/chat/completions", `{"model":"live-model","messages":[{"role":"user","content":"hi"}]}`); err != nil {
		t.Fatal(err)
	}
	liveTurn.End()

	// Automated(ctx) propagates across trace, step, tool, and model call.
	autoCtx := Automated(context.Background())
	autoCtx, tr := StartTrace(autoCtx, "auto-trace")
	stepCtx, step := StartStep(autoCtx, "auto-step")
	toolCtx, tool := StartTool(stepCtx, "auto-tool", "{}")
	if _, err := post(t, hc, toolCtx, url+"/v1/chat/completions", `{"model":"auto-model","messages":[{"role":"user","content":"run"}]}`); err != nil {
		t.Fatal(err)
	}
	tool.End()
	step.End()
	tr.End()

	// Scheduled(ctx) normalizes to automated and works with nil context.
	var nilCtx context.Context
	schedCtx, sched := StartTrace(Scheduled(nilCtx), "sched-trace")
	if _, err := post(t, hc, schedCtx, url+"/v1/chat/completions", `{"model":"sched-model","messages":[{"role":"user","content":"tick"}]}`); err != nil {
		t.Fatal(err)
	}
	sched.End()

	// Ignore stays sticky in both orders.
	ignoredAuto := Ignore(Automated(context.Background()))
	_, ignoredObs1 := StartTrace(ignoredAuto, "ignored-auto")
	ignoredObs1.End()
	autoIgnored := Automated(Ignore(context.Background()))
	_, ignoredObs2 := StartTrace(autoIgnored, "auto-ignored")
	ignoredObs2.End()
	if _, err := post(t, hc, autoIgnored, url+"/v1/chat/completions", `{"model":"ignored-model","messages":[{"role":"user","content":"skip"}]}`); err != nil {
		t.Fatal(err)
	}

	// Conversation RunKind option and tag detection.
	optConvCtx := Conversation(context.Background(), "conv-opt", RunKind("scheduled"))
	optConvCtx, optTurn := StartTurn(optConvCtx, "opt")
	if _, err := post(t, hc, optConvCtx, url+"/v1/chat/completions", `{"model":"opt-model","messages":[{"role":"user","content":"opt"}]}`); err != nil {
		t.Fatal(err)
	}
	optTurn.End()

	tagConvCtx := Conversation(context.Background(), "conv-tag", Tags("Test", "eval"))
	tagConvCtx, tagTurn := StartTurn(tagConvCtx, "tag")
	if _, err := post(t, hc, tagConvCtx, url+"/v1/chat/completions", `{"model":"tag-model","messages":[{"role":"user","content":"tag"}]}`); err != nil {
		t.Fatal(err)
	}
	tagTurn.End()

	unknownConvCtx := Conversation(context.Background(), "conv-unknown", RunKind("unknown"), Tags("support"))
	unknownConvCtx, unknownTurn := StartTurn(unknownConvCtx, "unknown")
	unknownTurn.End()

	flushNow(t)

	for _, name := range []string{
		"auto-trace", "auto-step", "execute_tool auto-tool", "chat auto-model",
		"sched-trace", "chat sched-model",
		"chat opt-model", "chat tag-model",
	} {
		attrs := g.named(t, name).attrs
		if got := attrs["zoroval.run.kind"]; got != "automated" {
			t.Errorf("%s zoroval.run.kind = %v, want automated", name, got)
		}
		if _, exists := attrs["zoroval.test"]; exists {
			t.Errorf("%s must not set zoroval.test, got %v", name, attrs["zoroval.test"])
		}
	}

	// Live and unknown-kind spans must not carry zoroval.run.kind.
	for _, name := range []string{"chat live-model"} {
		if got, exists := g.named(t, name).attrs["zoroval.run.kind"]; exists {
			t.Errorf("%s unexpectedly set zoroval.run.kind = %v", name, got)
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range g.spans {
		if s.name == "ignored-auto" || s.name == "auto-ignored" || s.name == "chat ignored-model" {
			t.Errorf("ignored span was emitted: %s", s.name)
		}
		if s.attrs["zoroval.conversation.id"] == "conv-unknown" {
			if got, exists := s.attrs["zoroval.run.kind"]; exists {
				t.Errorf("conv-unknown unexpectedly set zoroval.run.kind = %v", got)
			}
		}
	}
}
