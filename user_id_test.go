package zoroval

import (
	"context"
	"io"
	"net/http"
	"testing"
)

func TestFormatUserIDGoldenVectors(t *testing.T) {
	cases := []struct {
		name string
		hash bool
		salt string
		raw  string
		want string
	}{
		{name: "default salt", hash: true, salt: defaultUserIDSalt, raw: "alice@example.com", want: "u_e20667920c3736fb"},
		{name: "empty salt falls back to default", hash: true, salt: "", raw: "alice@example.com", want: "u_e20667920c3736fb"},
		{name: "custom salt", hash: true, salt: "my-app-salt", raw: "alice@example.com", want: "u_a51ab34cc9ea5781"},
		{name: "trimmed before hash", hash: true, salt: defaultUserIDSalt, raw: "  alice@example.com  ", want: "u_e20667920c3736fb"},
		{name: "hash off returns trimmed raw", hash: false, salt: "my-app-salt", raw: "  alice@example.com  ", want: "alice@example.com"},
		{name: "empty returns empty", hash: true, salt: defaultUserIDSalt, raw: "", want: ""},
		{name: "whitespace returns empty", hash: true, salt: defaultUserIDSalt, raw: "   \t\n ", want: ""},
		{name: "already hashed passes through", hash: true, salt: "my-app-salt", raw: "u_e20667920c3736fb", want: "u_e20667920c3736fb"},
		{name: "already hashed trimmed passes through", hash: true, salt: "my-app-salt", raw: "  u_0123456789abcdef  ", want: "u_0123456789abcdef"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config{hashUserID: tc.hash, userIDSalt: tc.salt}
			if got := cfg.formatUserID(tc.raw); got != tc.want {
				t.Errorf("formatUserID(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
	nearMisses := []string{
		"u_E20667920C3736FB",  // uppercase hex
		"u_e20667920c3736f",   // too short (17 chars)
		"u_e20667920c3736fb0", // too long (19 chars)
		"u_e20667920c3736fg",  // non-hex char
		"x_e20667920c3736fb",  // wrong prefix
	}
	cfg := &config{hashUserID: true, userIDSalt: defaultUserIDSalt}
	for _, raw := range nearMisses {
		got := cfg.formatUserID(raw)
		if got == raw || !isHashedUserID(got) {
			t.Errorf("near-miss %q should be hashed, got %q", raw, got)
		}
	}
}

func TestUserIDEnvConfigAndSaltIndependence(t *testing.T) {
	t.Setenv("ZOROVAL_HASH_USER_ID", "")
	t.Setenv("ZOROVAL_USER_ID_SALT", "")
	t.Setenv("ZOROVAL_INGEST_KEY", testKey)

	cfg := resolve(nil)
	if cfg.hashUserID {
		t.Fatal("hashUserID must default to false")
	}
	if cfg.userIDSalt != "" {
		t.Fatalf("userIDSalt must default to empty, got %q", cfg.userIDSalt)
	}

	for _, v := range []string{"1", "true", "TRUE", "yes", "Yes", "on", " ON "} {
		t.Setenv("ZOROVAL_HASH_USER_ID", v)
		cfg := resolve(nil)
		if !cfg.hashUserID {
			t.Errorf("ZOROVAL_HASH_USER_ID=%q: expected hashUserID=true", v)
		}
		// Must not derive salt from ZOROVAL_INGEST_KEY.
		if got := cfg.formatUserID("alice@example.com"); got != "u_e20667920c3736fb" {
			t.Errorf("ZOROVAL_HASH_USER_ID=%q: got %q, want default salt hash", v, got)
		}
	}

	for _, v := range []string{"", "0", "false", "no", "off", "maybe"} {
		t.Setenv("ZOROVAL_HASH_USER_ID", v)
		if resolve(nil).hashUserID {
			t.Errorf("ZOROVAL_HASH_USER_ID=%q: expected hashUserID=false", v)
		}
	}

	t.Setenv("ZOROVAL_HASH_USER_ID", "true")
	t.Setenv("ZOROVAL_USER_ID_SALT", "my-app-salt")
	if got := resolve(nil).formatUserID("alice@example.com"); got != "u_a51ab34cc9ea5781" {
		t.Errorf("env salt: got %q, want u_a51ab34cc9ea5781", got)
	}
	if got := resolve([]Option{WithUserIDSalt("")}).formatUserID("alice@example.com"); got != "u_e20667920c3736fb" {
		t.Errorf("WithUserIDSalt empty override: got %q, want default salt hash", got)
	}
}

func TestUserIDDefaultOffAndProviderFallbacks(t *testing.T) {
	t.Setenv("ZOROVAL_HASH_USER_ID", "")
	t.Setenv("ZOROVAL_USER_ID_SALT", "")
	g := newGateway(t)
	begin(t, g.URL)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})
	hc := &http.Client{Transport: Transport(nil)}

	// OpenAI Chat Completions user fallback (default OFF sends raw trimmed value).
	_, _ = post(t, hc, context.Background(), url+"/v1/chat/completions", `{"model":"m-openai-user","user":"  alice@example.com  ","messages":[{"role":"user","content":"hi"}]}`)
	// OpenAI Responses safety_identifier fallback.
	_, _ = post(t, hc, context.Background(), url+"/v1/responses", `{"model":"m-openai-sid","safety_identifier":"sid-123","input":"hi"}`)
	// OpenAI user takes precedence over safety_identifier.
	_, _ = post(t, hc, context.Background(), url+"/v1/chat/completions", `{"model":"m-openai-both","user":"u-first","safety_identifier":"sid-second","messages":[{"role":"user","content":"hi"}]}`)
	// OpenAI whitespace user falls back to safety_identifier.
	_, _ = post(t, hc, context.Background(), url+"/v1/responses", `{"model":"m-openai-ws","user":"   ","safety_identifier":"sid-fallback","input":"hi"}`)
	// Anthropic metadata.user_id fallback.
	_, _ = post(t, hc, context.Background(), url+"/v1/messages", `{"model":"m-anthropic","max_tokens":5,"metadata":{"user_id":"anth-user"},"messages":[{"role":"user","content":"hi"}]}`)

	// Explicit User on Conversation wins for standalone call.
	chatCtx := Conversation(context.Background(), "chat-standalone", User("explicit-standalone"))
	_, _ = post(t, hc, chatCtx, url+"/v1/chat/completions", `{"model":"m-explicit-standalone","user":"provider-user","messages":[{"role":"user","content":"hi"}]}`)

	// Explicit User on Conversation wins over provider user inside a turn.
	turnCtx := Conversation(context.Background(), "chat-turn", User("explicit-turn"))
	turnCtx, turn := StartTurn(turnCtx, "hi")
	_, _ = post(t, hc, turnCtx, url+"/v1/messages", `{"model":"m-explicit-turn","max_tokens":5,"metadata":{"user_id":"anth-other"},"messages":[{"role":"user","content":"hi"}]}`)
	turn.End()

	flushNow(t)

	checkUser := func(name, want string) {
		t.Helper()
		attrs := g.named(t, name).attrs
		if attrs["zoroval.user.id"] != want || attrs["user.id"] != want {
			t.Errorf("%s: got zoroval.user.id=%v user.id=%v, want %q", name, attrs["zoroval.user.id"], attrs["user.id"], want)
		}
	}
	checkUser("chat m-openai-user", "alice@example.com")
	checkUser("chat m-openai-sid", "sid-123")
	checkUser("chat m-openai-both", "u-first")
	checkUser("chat m-openai-ws", "sid-fallback")
	checkUser("chat m-anthropic", "anth-user")
	checkUser("chat m-explicit-standalone", "explicit-standalone")
	checkUser("turn", "explicit-turn")

	gen := g.named(t, "chat m-explicit-turn")
	if _, ok := gen.attrs["zoroval.user.id"]; ok {
		t.Errorf("chat m-explicit-turn should not inherit provider user when explicit User is set, got %v", gen.attrs["zoroval.user.id"])
	}
	if _, ok := gen.attrs["user.id"]; ok {
		t.Errorf("chat m-explicit-turn should not set user.id when explicit User is set, got %v", gen.attrs["user.id"])
	}
}

func TestUserIDHashingEndToEnd(t *testing.T) {
	t.Setenv("ZOROVAL_HASH_USER_ID", "")
	t.Setenv("ZOROVAL_USER_ID_SALT", "")
	g := newGateway(t)
	begin(t, g.URL, WithHashUserID(), WithUserIDSalt("my-app-salt"))
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})
	hc := &http.Client{Transport: Transport(nil)}

	// Explicit User is hashed on the turn span.
	ctx := Conversation(context.Background(), "chat-hashed", User("  alice@example.com  "))
	ctx, turn := StartTurn(ctx, "hi")
	_, _ = post(t, hc, ctx, url+"/v1/chat/completions", `{"model":"m-explicit-hashed","user":"provider-other","messages":[{"role":"user","content":"hi"}]}`)
	turn.End()

	// OpenAI fallback is hashed.
	_, _ = post(t, hc, context.Background(), url+"/v1/chat/completions", `{"model":"m-openai-hashed","user":"alice@example.com","messages":[{"role":"user","content":"hi"}]}`)
	// OpenAI Responses safety_identifier fallback is hashed.
	_, _ = post(t, hc, context.Background(), url+"/v1/responses", `{"model":"m-sid-hashed","safety_identifier":"alice@example.com","input":"hi"}`)
	// Anthropic metadata.user_id fallback is hashed.
	_, _ = post(t, hc, context.Background(), url+"/v1/messages", `{"model":"m-anthropic-hashed","max_tokens":5,"metadata":{"user_id":"alice@example.com"},"messages":[{"role":"user","content":"hi"}]}`)
	// Already-hashed ID passes through unchanged (not double-hashed).
	_, _ = post(t, hc, context.Background(), url+"/v1/chat/completions", `{"model":"m-prehashed","user":"u_e20667920c3736fb","messages":[{"role":"user","content":"hi"}]}`)

	flushNow(t)

	const wantCustom = "u_a51ab34cc9ea5781"
	for _, tc := range []struct {
		span string
		want string
	}{
		{span: "turn", want: wantCustom},
		{span: "chat m-openai-hashed", want: wantCustom},
		{span: "chat m-sid-hashed", want: wantCustom},
		{span: "chat m-anthropic-hashed", want: wantCustom},
		{span: "chat m-prehashed", want: "u_e20667920c3736fb"},
	} {
		attrs := g.named(t, tc.span).attrs
		if attrs["zoroval.user.id"] != tc.want || attrs["user.id"] != tc.want {
			t.Errorf("%s: got zoroval.user.id=%v user.id=%v, want %q", tc.span, attrs["zoroval.user.id"], attrs["user.id"], tc.want)
		}
	}
	if got := g.named(t, "chat m-explicit-hashed").attrs["zoroval.user.id"]; got != nil {
		t.Errorf("chat m-explicit-hashed: expected no provider fallback user, got %v", got)
	}
}
