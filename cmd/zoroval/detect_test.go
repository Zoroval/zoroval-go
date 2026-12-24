package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fixture copies a sample project to a git repository of its own.
func fixture(t *testing.T, name string) string {
	t.Helper()
	dir := project(t)
	root := filepath.Join("testdata", name)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		data, err := os.ReadFile(path)
		write(t, dir, strings.TrimSuffix(rel, ".txt"), string(data)) // go.mod.txt: a go.mod would hide the folder
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func detected(t *testing.T, dir string) (*report, string) {
	t.Helper()
	ta := newTestApp(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("request to %s", r.URL) })
	delete(ta.env, "ZOROVAL_INGEST_URL")
	out := ta.cli(0, "detect", dir, "--json")
	var r report
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "null") && !strings.Contains(out, `"tracked": null`) || strings.Contains(out, `\u0026`) {
		t.Errorf("empty lists or escapes in:\n%s", out)
	}
	return &r, ta.cli(0, "detect", dir)
}

func same(t *testing.T, what string, got any, want ...string) {
	t.Helper()
	var lines []string
	switch got := got.(type) {
	case []llmCall:
		for _, c := range got {
			lines = append(lines, fmt.Sprintf("%s:%d %s %s %s", c.File, c.Line, c.Provider, c.Library, c.API))
		}
	case []clientUse:
		for _, c := range got {
			lines = append(lines, fmt.Sprintf("%s:%d %s %v", c.File, c.Line, c.Library, c.Traced))
		}
	case []warning:
		for _, w := range got {
			lines = append(lines, fmt.Sprintf("%s:%d %s", w.File, w.Line, w.Kind))
		}
	case []entryPoint:
		for _, e := range got {
			lines = append(lines, fmt.Sprintf("%s:%d %s", e.File, e.Line, e.Kind))
		}
	}
	if !slices.Equal(lines, want) {
		t.Errorf("%s:\n%s\nwant:\n%s", what, strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestDetectOfficialClients(t *testing.T) {
	dir := fixture(t, "shop")
	write(t, dir, ".env", "OPENAI_API_KEY=hidden-value\nLANGFUSE_HOST=hidden-value\n")
	r, out := detected(t, dir)
	same(t, "calls", r.LLMCalls,
		"internal/chat/chat.go:37 openai openai-go Chat.Completions.New",
		"internal/chat/chat.go:45 openai openai-go Responses.New",
		"internal/claude/claude.go:12 anthropic anthropic-sdk-go Messages.NewStreaming")
	same(t, "clients", r.Clients, "internal/chat/chat.go:23 openai-go false", "internal/claude/claude.go:9 anthropic-sdk-go false")
	same(t, "warnings", r.Warnings,
		"cmd/api/main.go:11 no_shutdown_handling",
		"internal/chat/chat.go:45 no_chat_context",
		"internal/claude/claude.go:12 no_chat_context")
	same(t, "entry points", r.EntryPoints, "cmd/api/main.go:10 server", "cmd/migrate/main.go:5 script")
	if !slices.Equal(r.Cases, []int{1, 7, 9}) || !slices.Equal(r.ExplainOnly, []int{8}) {
		t.Errorf("cases %v, explain only %v", r.Cases, r.ExplainOnly)
	}
	if s, ok := r.Servers["gin"]; !ok || s.ShutdownHandling {
		t.Errorf("servers %v", r.Servers)
	}
	if r.Packages["go"]["github.com/openai/openai-go/v3"] != "v3.8.1" || r.Packages["go"]["github.com/tidwall/gjson"] != "" {
		t.Errorf("packages %v", r.Packages)
	}
	env := r.Env.EnvFiles
	if len(env) != 1 || !slices.Equal(env[0].Names, []string{"OPENAI_API_KEY", "LANGFUSE_HOST"}) || !*env[0].Ignored || *env[0].Tracked {
		t.Errorf("env files %+v", env)
	}
	contains(t, strings.Join(r.Plan, "\n"),
		"`go get github.com/zoroval/zoroval-go`", "`zoroval.Init()` at the start of main in cmd/api/main.go:10",
		"OpenAI client: pass `option.WithMiddleware(zoroval.Middleware())` to `openai.NewClient` (internal/chat/chat.go:23)",
		"Anthropic client: pass `option.WithMiddleware(zoroval.Middleware())`",
		"`ctx = zoroval.Conversation(ctx, req.SessionID)`", "zoroval.StartTrace(ctx, name)", "zoroval.Ignore(ctx)", "zoroval.Shutdown(ctx)", "Go does not read .env", "authorized production deployment")
	contains(t, out, "Cases: 1, 7, 9; explain only: 8", "LLM call: internal/chat/chat.go:37", "Warning: cmd/api/main.go:11", "Plan:")
	for _, w := range r.Warnings {
		if w.Kind == "no_chat_context" {
			contains(t, w.Message, "zoroval.StartTrace(ctx, name)", "zoroval.Ignore(ctx)", "untraced client")
		}
	}
}

func TestDetectHTTPClientLibraries(t *testing.T) {
	r, _ := detected(t, fixture(t, "community"))
	same(t, "calls", r.LLMCalls,
		"main.go:41 openai go-openai CreateChatCompletion",
		"main.go:42 gemini genai Chat.SendMessage")
	same(t, "clients", r.Clients, "main.go:26 genai false", "main.go:37 go-openai true")
	same(t, "warnings", r.Warnings)
	plan := strings.Join(r.Plan, "\n")
	contains(t, plan, "Gemini client: set `HTTPClient: &http.Client{Transport: zoroval.Transport(nil)}`",
		"zoroval.Conversation(ctx, fmt.Sprint(chatID))", "call `zoroval.Shutdown(ctx)` after the server has stopped")
	for _, done := range []string{"go get", "Init()` at the start", "go-openai client", "godotenv"} {
		if strings.Contains(plan, done) {
			t.Errorf("plan repeats a finished step (%s):\n%s", done, plan)
		}
	}
	contains(t, strings.Join(r.Notes, "\n"), "Go version below 1.22")
	if !r.Env.DotenvLoader || !r.Servers["net-http"].ShutdownHandling {
		t.Errorf("env %+v, servers %v", r.Env, r.Servers)
	}
}

func TestDetectPlainHTTP(t *testing.T) {
	r, _ := detected(t, fixture(t, "plain"))
	same(t, "calls", r.LLMCalls,
		"main.go:24 openai net/http chat/completions",
		"main.go:29 anthropic net/http messages",
		"main.go:35 gemini net/http generateContent",
		"main.go:39 openai net/http responses")
	same(t, "warnings", r.Warnings, "main.go:35 no_chat_context")
	contains(t, r.Warnings[0].Message, "http.NewRequestWithContext", "zoroval.StartTrace(ctx, name)", "zoroval.Ignore(ctx)", "untraced client")
	contains(t, strings.Join(r.Plan, "\n"), "Plain HTTP calls (main.go:24, main.go:29, main.go:35 and 1 more)", "ask the developer which variable is the chat id")
}

func TestDetectServerlessAndOpenTelemetry(t *testing.T) {
	r, _ := detected(t, fixture(t, "function"))
	same(t, "calls", r.LLMCalls, "main.go:21 openai openai-go Chat.Completions.New")
	same(t, "warnings", r.Warnings)
	same(t, "entry points", r.EntryPoints, "main.go:14 aws_lambda")
	if !slices.Equal(r.Cases, []int{3, 7, 9}) || r.Tracing.OTel == nil || !r.Tracing.OTel.SDK {
		t.Errorf("cases %v, tracing %+v", r.Cases, r.Tracing)
	}
	contains(t, strings.Join(r.Plan, "\n"), "zoroval.Flush(ctx)", "zoroval.Conversation(ctx, conversationID)")
	contains(t, strings.Join(r.Notes, "\n"), "does not use or change it")
}

func TestDetectWithoutModelCalls(t *testing.T) {
	dir := project(t)
	write(t, dir, "broken.go", "not go")
	write(t, dir, "main.go", "package main\n\nfunc main() {}\n")
	r, _ := detected(t, dir)
	contains(t, strings.Join(r.Notes, "\n"), "1 Go files could not be parsed", "No OpenAI, Anthropic or Gemini client")
	if len(r.Plan) != 2 {
		t.Errorf("plan: %v", r.Plan)
	}
}

func TestDetectProgress(t *testing.T) {
	fake := newFakeApp()
	ta := newTestApp(t, fake.ServeHTTP)
	ta.env["ZOROVAL_SETUP"] = testCode
	ta.cli(0, "detect", fixture(t, "shop"))
	got, _ := json.Marshal(fake.bodies[1])
	if len(fake.bodies) != 2 || fake.bodies[0]["event"] != "started" ||
		string(got) != `{"code":"`+testCode+`","detail":{"apps":["openai","anthropic","gin"]},"event":"detected"}` {
		t.Errorf("progress: %v", fake.bodies)
	}
}
