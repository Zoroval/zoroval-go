package zoroval

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "zv_ingest_aaaaaaaaaaaa_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type gotSpan struct {
	name, trace, id, parent string
	attrs                   map[string]any
	status                  string
}

// gateway collects spans; handle, when set, answers first and returns true if it did.
type gateway struct {
	*httptest.Server
	mu     sync.Mutex
	spans  []gotSpan
	raw    [][]byte
	handle func(w http.ResponseWriter, r *http.Request) bool
}

func newGateway(t testing.TB) *gateway {
	g := &gateway{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.handle != nil && g.handle(w, r) {
			return
		}
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		raw, _ := io.ReadAll(z)
		var body struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []struct {
						TraceID, SpanID, ParentSpanID, Name string
						Attributes                          []struct {
							Key   string
							Value map[string]any
						}
						Status struct{ Message string }
					}
				}
			}
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("not JSON: %v", err)
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		g.raw = append(g.raw, raw)
		for _, s := range body.ResourceSpans[0].ScopeSpans[0].Spans {
			out := gotSpan{name: s.Name, trace: s.TraceID, id: s.SpanID, parent: s.ParentSpanID, status: s.Status.Message, attrs: map[string]any{}}
			for _, a := range s.Attributes {
				for _, v := range a.Value {
					out.attrs[a.Key] = v
				}
			}
			g.spans = append(g.spans, out)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *gateway) named(t *testing.T, name string) gotSpan {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range g.spans {
		if s.name == name {
			return s
		}
	}
	t.Fatalf("no span %q in %v", name, g.spans)
	return gotSpan{}
}

func begin(t testing.TB, url string, opts ...Option) {
	t.Helper()
	Init(append([]Option{WithAPIKey(testKey), WithIngestURL(url), WithServiceName("test")}, opts...)...)
	if active.Load() == nil {
		t.Fatal("tracing did not start")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = Shutdown(ctx)
	})
}

func flushNow(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Flush(ctx); err != nil {
		t.Fatal(err, Status())
	}
}

const chatReply = `{"id":"chatcmpl-1","model":"gpt-5-2026","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"Sure","tool_calls":[{"id":"call_1","type":"function","function":{"name":"book","arguments":"{\"email\":\"a@b.com\"}"}}]}}],"usage":{"prompt_tokens":12,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4}}}`

func provider(t testing.TB, h http.HandlerFunc) string {
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func post(t testing.TB, hc *http.Client, ctx context.Context, url, body string) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	return string(out), err
}

func TestChatInConversation(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL, WithBasicRedaction(), WithEnvironment("prod"))
	sent := `{"model":"gpt-5","temperature":0.5,"max_tokens":10,"messages":[{"role":"system","content":"Be kind"},` +
		`{"role":"user","content":[{"type":"text","text":"mail me at joe@site.com \u00e9"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"image_url","image_url":{"url":"https://x.com/a.png"}}]}]}`
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		if b, _ := io.ReadAll(r.Body); string(b) != sent {
			t.Errorf("the provider got %q", b)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})
	hc := &http.Client{Transport: Transport(nil)}
	ctx := Conversation(context.Background(), "chat-1", User("u1"), Tags("beta"))
	ctx, turn := StartTurn(ctx, "mail me at joe@site.com")
	got, err := post(t, hc, ctx, url+"/v1/chat/completions", sent)
	if err != nil || got != chatReply {
		t.Fatal(got, err)
	}
	turn.SetOutput("Sure")
	turn.SetMetadata("plan", "free")
	turn.End()
	flushNow(t)

	top, gen := g.named(t, "turn"), g.named(t, "chat gpt-5")
	if gen.parent != top.id || gen.trace != top.trace || top.parent != "" {
		t.Fatal("not one trace", top, gen)
	}
	want := map[string]any{
		"zoroval.conversation.id": "chat-1", "gen_ai.conversation.id": "chat-1", "gen_ai.response.model": "gpt-5-2026",
		"gen_ai.request.temperature": 0.5, "gen_ai.request.max_tokens": "10", "gen_ai.usage.input_tokens": "12",
		"gen_ai.usage.cache_read.input_tokens": "4", "zoroval.redacted": true, "zoroval.observation.type": "generation",
		"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"text","content":"Sure"},{"type":"tool_call","id":"call_1","name":"book","arguments":"{\"email\":\"[EMAIL]\"}"}],"finish_reason":"tool_calls"}]`,
		"zoroval.tool_calls":     `[{"id":"call_1","name":"book","arguments":"{\"email\":\"[EMAIL]\"}"}]`,
		"gen_ai.input.messages": `[{"role":"system","parts":[{"type":"text","content":"Be kind"}]},{"role":"user","parts":[{"type":"text","content":"mail me at [EMAIL] é"},` +
			`{"type":"image","content":"[image omitted]"},{"type":"image","content":"[image omitted]","uri":"https://x.com/a.png"}]}]`,
	}
	for key, value := range want {
		if gen.attrs[key] != value {
			t.Errorf("%s:\n got  %v\n want %v", key, gen.attrs[key], value)
		}
	}
	for key, value := range map[string]any{"zoroval.grouping": "explicit", "zoroval.user.id": "u1", "zoroval.input": `"mail me at [EMAIL]"`,
		"zoroval.output": `"Sure"`, "zoroval.metadata": `{"plan":"free"}`} {
		if top.attrs[key] != value {
			t.Errorf("%s: got %v want %v", key, top.attrs[key], value)
		}
	}
	if s := Status(); s.Sent != 2 || s.Dropped != 0 || s.Waiting != 0 {
		t.Error(s)
	}
	if used := active.Load().budget.used.Load(); used != 0 {
		t.Error("captured bytes not given back:", used)
	}
	if err := Shutdown(context.Background()); err != nil {
		t.Error(err)
	}
	if s := Status(); s.Enabled || s.Sent != 2 {
		t.Error("final numbers lost after Shutdown:", s)
	}
}

func TestStreamReachesAppAtOnce(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	step := make(chan bool)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, word := range []string{"Hel", "lo"} {
			fmt.Fprintf(w, "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", word)
			w.(http.Flusher).Flush()
			<-step // the next chunk is only sent after the app has this one
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n")
	})
	hc := &http.Client{Transport: Transport(nil)}
	resp, err := hc.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","stream":true,"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	for _, word := range []string{"Hel", "lo"} {
		n, err := resp.Body.Read(buf)
		if err != nil || !strings.Contains(string(buf[:n]), word) {
			t.Fatal(string(buf[:n]), err)
		}
		step <- true
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	flushNow(t)
	s := g.named(t, "chat m")
	if s.attrs["gen_ai.output.messages"] != `[{"role":"assistant","parts":[{"type":"text","content":"Hello"}],"finish_reason":"stop"}]` ||
		s.attrs["gen_ai.usage.output_tokens"] != "2" || s.attrs["gen_ai.response.time_to_first_chunk"] == nil {
		t.Fatal(s.attrs)
	}
}

func TestResponsesAPI(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	whole := `{"id":"resp_2","model":"gpt-5","status":"completed","output":[{"type":"web_search_call","id":"ws","action":{"type":"search","query":"rain","sources":[{"url":"https://a.b"}]}},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Dry"}]}],"usage":{"input_tokens":7,"output_tokens":1}}`
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", whole)
	})
	ctx, turn := StartTurn(context.Background(), "rain?")
	_, err := post(t, &http.Client{Transport: Transport(nil)}, ctx, url+"/v1/responses", `{"model":"gpt-5","input":"rain?","previous_response_id":"resp_1","stream":true}`)
	if err != nil {
		t.Fatal(err)
	}
	turn.End()
	flushNow(t)
	s := g.named(t, "chat gpt-5")
	if s.attrs["gen_ai.output.messages"] != `[{"role":"assistant","parts":[{"type":"tool_call","id":"ws","name":"web_search","arguments":"{\"query\":\"rain\"}"},{"type":"tool_call_response","id":"ws","response":[{"url":"https://a.b"}]}]},{"role":"assistant","parts":[{"type":"text","content":"Dry"}],"finish_reason":"completed"}]` {
		t.Error(s.attrs["gen_ai.output.messages"])
	}
	if s.attrs["gen_ai.openai.previous_response_id"] != "resp_1" || g.named(t, "turn").attrs["zoroval.grouping"] != "response_chain" {
		t.Error("the response chain was lost")
	}
}

func TestErrors(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down"}}`)
	})
	hc := &http.Client{Transport: Transport(nil)}
	_, _ = post(t, hc, context.Background(), url+"/v1/chat/completions", `{"model":"limited","messages":[]}`)
	boom := errors.New("boom")
	failing := &http.Client{Transport: Transport(roundTrip(func(*http.Request) (*http.Response, error) { return nil, boom }))}
	if _, err := post(t, failing, context.Background(), url+"/v1/chat/completions", `{"model":"down","messages":[]}`); !errors.Is(err, boom) {
		t.Fatal("the app must get its own error:", err)
	}
	flushNow(t)
	if s := g.named(t, "chat limited"); s.status != "RateLimitError: 429 slow down" {
		t.Error(s.status)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOffLeavesCallsAlone(t *testing.T) {
	Init(WithAPIKey(""))
	var seen *http.Request
	hc := Transport(roundTrip(func(r *http.Request) (*http.Response, error) { seen = r; return nil, errors.New("x") }))
	req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", strings.NewReader("{}"))
	_, _ = hc.RoundTrip(req)
	if seen != req {
		t.Error("the request was changed while tracing is off")
	}
	begin(t, "http://127.0.0.1:9")
	for _, r := range []struct{ method, path string }{{"GET", "/v1/responses"}, {"POST", "/v1/files"}} {
		req, _ := http.NewRequest(r.method, "https://api.openai.com"+r.path, strings.NewReader("{}"))
		_, _ = hc.RoundTrip(req)
		if seen != req {
			t.Error("not a model call, but it was changed:", r)
		}
	}
}

// Nothing in a call may wait for the background. Here the background is frozen for good, the queue
// fills up, and every call must still finish.
func TestFrozenBackgroundNeverBlocksCalls(t *testing.T) {
	cfg := resolve([]Option{WithAPIKey(testKey), WithIngestURL("http://127.0.0.1:9")})
	cfg.maxQueueRecords, cfg.maxCaptureBytes = 8, 1<<20
	c := newClient(cfg) // never started
	active.Store(c)
	defer active.Store(nil)
	mw := Middleware()
	next := func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(chatReply))}, nil
	}
	done := make(chan bool)
	go func() {
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					ctx, turn := StartTurn(context.Background(), "hi")
					req, _ := http.NewRequestWithContext(ctx, "POST", "https://api.openai.com/v1/chat/completions", bytes.NewReader(make([]byte, 100<<10)))
					resp, _ := mw(req, next)
					if b, _ := io.ReadAll(resp.Body); string(b) != chatReply {
						t.Error("the reply was changed")
					}
					resp.Body.Close()
					turn.End()
				}
			}()
		}
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("calls waited for the background")
	}
	if c.dropped.Load() != 2000-8 {
		t.Error("dropped", c.dropped.Load())
	}
	if used := c.budget.used.Load(); used > cfg.maxCaptureBytes {
		t.Error("over the memory cap:", used)
	}
}

func TestGatewayFailures(t *testing.T) {
	g := newGateway(t)
	tries, ids := 0, map[string]bool{}
	g.handle = func(w http.ResponseWriter, r *http.Request) bool {
		tries++
		ids[r.Header.Get("X-Zoroval-Batch-Id")] = true
		if tries < 3 {
			w.WriteHeader(503)
			return true
		}
		return false
	}
	begin(t, g.URL)
	_, turn := StartTrace(context.Background(), "job")
	turn.End()
	flushNow(t)
	if g.named(t, "job").attrs["zoroval.grouping"] != "not_chat" || tries != 3 || len(ids) != 1 {
		t.Error("tries", tries, "ids", len(ids))
	}
	g.handle = func(w http.ResponseWriter, r *http.Request) bool { w.WriteHeader(401); return true }
	_, turn = StartTrace(context.Background(), "refused")
	turn.End()
	for i := 0; i < 400 && active.Load() != nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if active.Load() != nil {
		t.Error("a refused key must turn tracing off")
	}
}

func TestRequestSentAgain(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	body := `{"model":"again","messages":[{"role":"user","content":"once"}]}`
	hc := &http.Client{Transport: Transport(roundTrip(func(r *http.Request) (*http.Response, error) {
		_, _ = io.CopyN(io.Discard, r.Body, 20) // the connection breaks, the transport starts over
		r.Body.Close()
		r.Body, _ = r.GetBody()
		if b, _ := io.ReadAll(r.Body); string(b) != body {
			t.Errorf("second try sent %q", b)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(chatReply)), Header: http.Header{}}, nil
	}))}
	_, _ = post(t, hc, context.Background(), "https://api.openai.com/v1/chat/completions", body)
	flushNow(t)
	if got := g.named(t, "chat again").attrs["gen_ai.input.messages"]; got != `[{"role":"user","parts":[{"type":"text","content":"once"}]}]` {
		t.Error(got)
	}
}

func TestSampleMatchesOtherSDKs(t *testing.T) {
	kept := ""
	for i := 0; i < 16; i++ {
		if keep(&span{conversation: fmt.Sprint("chat-", i)}, 0.5) {
			kept += fmt.Sprint(i, " ")
		}
	}
	if kept != samplesPython {
		t.Errorf("got %q want %q", kept, samplesPython)
	}
}

func TestShutdownLeavesNothingRunning(t *testing.T) {
	before := runtime.NumGoroutine()
	Init(WithAPIKey(testKey), WithIngestURL("http://127.0.0.1:9"))
	_, turn := StartTurn(context.Background(), "x")
	turn.End()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if Shutdown(ctx) == nil {
		t.Error("the gateway is down, Shutdown should say so")
	}
	if time.Since(start) > 2*time.Second {
		t.Error("Shutdown took", time.Since(start))
	}
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before {
		t.Error("goroutines", before, after)
	}
}

func TestShutdownWhenGatewayHangs(t *testing.T) {
	release := make(chan bool)
	g := newGateway(t)
	g.handle = func(w http.ResponseWriter, r *http.Request) bool { <-release; return true }
	defer close(release)
	Init(WithAPIKey(testKey), WithIngestURL(g.URL))
	_, turn := StartTurn(context.Background(), "x")
	turn.End()
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond) // long enough to be mid-send
	defer cancel()
	start := time.Now()
	if Shutdown(ctx) == nil {
		t.Error("nothing was sent, Shutdown should say so")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Error("Shutdown took", took)
	}
}

func TestLargestSpanFitsGateway(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	active.Load().unpaced.Store(true) // this is about size, not pace
	big := strings.Repeat("words \\n", 1<<19)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"%s"}}]}`, big)
	})
	body := `{"model":"big","messages":[{"role":"user","content":"` + big + `"}],"tools":[{"d":"` + big + `"}]}`
	if _, err := post(t, &http.Client{Transport: Transport(nil)}, context.Background(), url+"/v1/chat/completions", body); err != nil {
		t.Fatal(err)
	}
	flushNow(t)
	size := 0
	for key, v := range g.named(t, "chat big").attrs {
		size += len(key) + len(fmt.Sprint(v))
	}
	if size > 4<<20-64<<10 || size < 1<<20 {
		t.Error("span content is", size)
	}
}

// Computed with the Python SDK's rule.
const samplesPython = "0 1 4 7 9 13 15 "

func TestFlushWakesBackoffSleep(t *testing.T) {
	g := newGateway(t)
	var tries atomic.Int32
	firstFailed := make(chan struct{})
	g.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if tries.Add(1) == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusServiceUnavailable)
			close(firstFailed)
			return true
		}
		return false
	}
	begin(t, g.URL)
	_, turn := StartTrace(context.Background(), "retry-on-flush")
	turn.End()
	select {
	case <-firstFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("first send attempt did not happen")
	}
	// Let send enter the 30s backoff select before calling Flush.
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := Flush(ctx); err != nil {
		t.Fatal(err, Status())
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Flush took %v, expected backoff sleep to wake immediately", took)
	}
	if s := Status(); s.Sent != 1 || s.Dropped != 0 || s.Waiting != 0 {
		t.Errorf("unexpected stats: %+v", s)
	}
	if tries.Load() != 2 {
		t.Errorf("got %d tries, want 2", tries.Load())
	}
}

func TestShutdownRespectsCallerDeadline(t *testing.T) {
	g := newGateway(t)
	g.handle = func(w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-time.After(5500 * time.Millisecond):
			return false
		case <-r.Context().Done():
			return true
		}
	}
	Init(WithAPIKey(testKey), WithIngestURL(g.URL), WithServiceName("test"))
	if active.Load() == nil {
		t.Fatal("tracing did not start")
	}
	_, turn := StartTurn(context.Background(), "slow-shutdown")
	turn.End()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	start := time.Now()
	if err := Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown should respect caller deadline past 5s: %v %+v", err, Status())
	}
	if took := time.Since(start); took < 5*time.Second {
		t.Errorf("Shutdown returned too early: %v", took)
	}
	if s := Status(); s.Enabled || s.Sent != 1 || s.Waiting != 0 {
		t.Errorf("unexpected final stats: %+v", s)
	}
}

func TestAuthRefusalUnblocksFlush(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			g := newGateway(t)
			g.handle = func(w http.ResponseWriter, r *http.Request) bool {
				time.Sleep(50 * time.Millisecond)
				w.WriteHeader(code)
				_, _ = io.WriteString(w, `{"message":"bad key"}`)
				return true
			}
			begin(t, g.URL)
			for i := 0; i < 3; i++ {
				_, turn := StartTrace(context.Background(), fmt.Sprintf("refused-%d", i))
				turn.End()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			start := time.Now()
			if err := Flush(ctx); err != nil {
				t.Fatalf("Flush should unblock on HTTP %d: %v %+v", code, err, Status())
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("Flush took %v, want prompt unblock on HTTP %d", took, code)
			}
			if active.Load() != nil {
				t.Errorf("expected client to self-disable on HTTP %d", code)
			}
			var s Stats
			for i := 0; i < 50; i++ {
				s = Status()
				if s.Waiting == 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if s.Enabled || s.Sent != 0 || s.Dropped != 3 || s.Waiting != 0 {
				t.Errorf("unexpected final stats on HTTP %d: %+v", code, s)
			}
			if !strings.Contains(s.LastError, fmt.Sprint(code)) {
				t.Errorf("LastError %q missing %d", s.LastError, code)
			}
		})
	}
}

func TestBackoffDelayJitter(t *testing.T) {
	for failures := 0; failures <= 10; failures++ {
		wantMax := min(500*time.Millisecond<<min(failures, 7), time.Minute)
		wantMin := wantMax / 2
		seen := map[time.Duration]bool{}
		for i := 0; i < 200; i++ {
			d := backoffDelay(failures)
			if d < wantMin || d > wantMax {
				t.Fatalf("failures=%d: got %v, want [%v, %v]", failures, d, wantMin, wantMax)
			}
			seen[d] = true
		}
		if len(seen) < 2 {
			t.Errorf("failures=%d: expected jittered durations, saw only %v", failures, seen)
		}
	}
}

type scriptBody struct {
	data       []byte
	readErr    error
	panicClose bool
	sent       bool
}

func (b *scriptBody) Read(p []byte) (int, error) {
	if !b.sent && len(b.data) > 0 {
		b.sent = true
		n := copy(p, b.data)
		return n, nil
	}
	if b.readErr != nil {
		return 0, b.readErr
	}
	return 0, io.EOF
}

func (b *scriptBody) Close() error {
	if b.panicClose {
		panic("close boom")
	}
	return nil
}

func callMiddlewareDroppedBody(mw func(*http.Request, func(*http.Request) (*http.Response, error)) (*http.Response, error)) {
	req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", bytes.NewReader(make([]byte, 100<<10)))
	resp, err := mw(req, func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{},
			Body:       &scriptBody{data: bytes.Repeat([]byte("a"), 64<<10)},
		}, nil
	})
	if err != nil {
		return
	}
	// Intentionally read only part of the body and return without Close.
	_, _ = resp.Body.Read(make([]byte, 1024))
}

func TestCaptureReleasesBudgetOnErrorsAndUnclosedBody(t *testing.T) {
	t.Run("transport panic", func(t *testing.T) {
		g := newGateway(t)
		begin(t, g.URL)
		c := active.Load()
		req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", bytes.NewReader(make([]byte, 100<<10)))
		var caught any
		func() {
			defer func() { caught = recover() }()
			_, _ = Middleware()(req, func(r *http.Request) (*http.Response, error) {
				_, _ = io.Copy(io.Discard, r.Body)
				panic("transport boom")
			})
		}()
		if caught != "transport boom" {
			t.Fatalf("expected panic to propagate, got %v", caught)
		}
		flushNow(t)
		if used := c.budget.used.Load(); used != 0 {
			t.Errorf("budget leaked after transport panic: %d", used)
		}
	})

	t.Run("body read error", func(t *testing.T) {
		g := newGateway(t)
		begin(t, g.URL)
		c := active.Load()
		req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", bytes.NewReader(make([]byte, 100<<10)))
		readErr := errors.New("reset by peer")
		resp, err := Middleware()(req, func(r *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{},
				Body:       &scriptBody{data: bytes.Repeat([]byte("a"), 64<<10), readErr: readErr},
			}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(resp.Body); !errors.Is(err, readErr) {
			t.Fatalf("got err %v, want %v", err, readErr)
		}
		flushNow(t)
		if used := c.budget.used.Load(); used != 0 {
			t.Errorf("budget leaked after body read error: %d", used)
		}
	})

	t.Run("body close panic", func(t *testing.T) {
		g := newGateway(t)
		begin(t, g.URL)
		c := active.Load()
		req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", bytes.NewReader(make([]byte, 100<<10)))
		resp, err := Middleware()(req, func(r *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{},
				Body:       &scriptBody{data: bytes.Repeat([]byte("a"), 64<<10), panicClose: true},
			}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = resp.Body.Read(make([]byte, 1024))
		var caught any
		func() {
			defer func() { caught = recover() }()
			_ = resp.Body.Close()
		}()
		if caught != "close boom" {
			t.Fatalf("expected close panic to propagate, got %v", caught)
		}
		flushNow(t)
		if used := c.budget.used.Load(); used != 0 {
			t.Errorf("budget leaked after body close panic: %d", used)
		}
	})

	t.Run("unclosed body early return", func(t *testing.T) {
		g := newGateway(t)
		begin(t, g.URL)
		c := active.Load()
		callMiddlewareDroppedBody(Middleware())
		if c.budget.used.Load() == 0 {
			t.Fatal("expected capture budget to be held before GC")
		}
		for i := 0; i < 50 && c.budget.used.Load() != 0; i++ {
			runtime.GC()
			time.Sleep(10 * time.Millisecond)
		}
		if used := c.budget.used.Load(); used != 0 {
			t.Errorf("budget leaked after unclosed body was dropped: %d", used)
		}
	})
}
