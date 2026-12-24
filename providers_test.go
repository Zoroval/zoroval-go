package zoroval

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAnthropic(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, e := range []string{
				`{"type":"message_start","message":{"id":"msg_2","model":"claude-x","usage":{"input_tokens":5,"cache_read_input_tokens":7,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hel"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu_1","name":"book","input":{}}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"day\":"}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"5}"}}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`,
				`{"type":"message_stop"}`,
			} {
				fmt.Fprintf(w, "event: x\ndata: %s\n\n", e)
			}
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_1","model":"claude-x","stop_reason":"end_turn","content":[{"type":"text","text":"Hi"}],"usage":{"input_tokens":2,"output_tokens":1}}`)
	})
	hc := &http.Client{Transport: Transport(nil)}
	body := `{"model":"%s","max_tokens":9,"system":"Be kind"%s,"messages":[{"role":"user","content":[{"type":"text","text":"q"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_0","content":[{"type":"text","text":"done"}]}]}]}`
	for _, c := range [][2]string{{"whole", ""}, {"streamed", `,"stream":true`}} {
		if _, err := post(t, hc, context.Background(), url+"/v1/messages", fmt.Sprintf(body, c[0], c[1])); err != nil {
			t.Fatal(err)
		}
	}
	flushNow(t)
	check := func(name string, want map[string]any) {
		t.Helper()
		got := g.named(t, name).attrs
		for key, value := range want {
			if got[key] != value {
				t.Errorf("%s %s:\n got  %v\n want %v", name, key, got[key], value)
			}
		}
	}
	check("chat whole", map[string]any{
		"gen_ai.provider.name": "anthropic", "gen_ai.system_instructions": `[{"type":"text","content":"Be kind"}]`,
		"gen_ai.input.messages":  `[{"role":"user","parts":[{"type":"text","content":"q"},{"type":"image","content":"[image omitted]"}]},{"role":"user","parts":[{"type":"tool_call_response","id":"tu_0","response":"done"}]}]`,
		"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"text","content":"Hi"}],"finish_reason":"end_turn"}]`,
	})
	check("chat streamed", map[string]any{
		"gen_ai.output.messages":     `[{"role":"assistant","parts":[{"type":"reasoning","content":"hmm"},{"type":"text","content":"Hello"},{"type":"tool_call","id":"tu_1","name":"book","arguments":"{\"day\":5}"}],"finish_reason":"tool_use"}]`,
		"zoroval.tool_calls":         `[{"id":"tu_1","name":"book","arguments":"{\"day\":5}"}]`,
		"gen_ai.usage.input_tokens":  "12",
		"gen_ai.usage.output_tokens": "9", "gen_ai.usage.cache_read.input_tokens": "7", "gen_ai.response.id": "msg_2",
	})
}

func TestGemini(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "blocked") {
			_, _ = io.WriteString(w, `{"promptFeedback":{"blockReason":"SAFETY"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"think","thought":true}]}}],"modelVersion":"gemini-3-001","responseId":"r1"}

data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hel"}]}}]}

data: {"candidates":[{"content":{"role":"model","parts":[{"text":"lo"},{"functionCall":{"name":"book","args":{"day":5}}},{"inlineData":{"mimeType":"image/png","data":"AAAA"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":3,"thoughtsTokenCount":2}}

`)
	})
	hc := &http.Client{Transport: Transport(nil)}
	body := `{"systemInstruction":{"parts":[{"text":"Be kind"}]},"generationConfig":{"temperature":0.5,"maxOutputTokens":9},"contents":[{"role":"user","parts":[{"text":"q"},{"fileData":{"mimeType":"video/mp4","fileUri":"gs://b/v.mp4"}}]},{"role":"model","parts":[{"functionCall":{"name":"f","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"ok":true}}}]}]}`
	for _, path := range []string{"/v1beta/models/gemini-3:streamGenerateContent?alt=sse", "/v1/projects/p/locations/l/publishers/google/models/blocked:generateContent"} {
		if _, err := post(t, hc, context.Background(), url+path, body); err != nil {
			t.Fatal(err)
		}
	}
	flushNow(t)
	got := g.named(t, "chat gemini-3").attrs
	for key, value := range map[string]any{
		"gen_ai.provider.name": "gcp.gemini", "gen_ai.request.temperature": 0.5, "gen_ai.request.max_tokens": "9", "gen_ai.request.stream": true,
		"gen_ai.response.model": "gemini-3-001", "gen_ai.usage.output_tokens": "5", "gen_ai.usage.reasoning.output_tokens": "2",
		"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"reasoning","content":"think"},{"type":"text","content":"Hello"},{"type":"tool_call","id":null,"name":"book","arguments":"{\"day\":5}"},{"type":"image","content":"[image omitted]"}],"finish_reason":"STOP"}]`,
		"gen_ai.input.messages":  `[{"role":"user","parts":[{"type":"text","content":"q"},{"type":"video","content":"[video omitted]","uri":"gs://b/v.mp4"}]},{"role":"assistant","parts":[{"type":"tool_call","id":null,"name":"f","arguments":"{}"}]},{"role":"tool","parts":[{"type":"tool_call_response","id":null,"name":"f","response":{"ok":true}}]}]`,
	} {
		if got[key] != value {
			t.Errorf("%s:\n got  %v\n want %v", key, got[key], value)
		}
	}
	if s := g.named(t, "chat blocked").attrs["gen_ai.output.messages"]; s != `[{"role":"assistant","parts":[],"finish_reason":"SAFETY"}]` {
		t.Error(s)
	}
}

func TestToolRunsLinkToCalls(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"model":"m","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","function":{"name":"add","arguments":"{\"a\":1,\"b\":2}"}},{"id":"c2","function":{"name":"add","arguments":"{\"a\":3}"}}]}}]}`)
	})
	ctx, turn := StartTurn(Conversation(context.Background(), "tools"), "add")
	resp := func() *http.Response {
		req, _ := http.NewRequestWithContext(ctx, "POST", url+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
		resp, err := (&http.Client{Transport: Transport(nil)}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}()
	_, early := StartTool(ctx, "add", `{"b":2, "a":1}`) // runs while the reply is still open
	early.SetOutput("3")
	early.End()
	time.Sleep(50 * time.Millisecond)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	_, given := StartTool(ctx, "add", `{"a":3}`, ToolCallID("c9"))
	given.End()
	_, unknown := StartTool(ctx, "other", "")
	unknown.End()
	turn.End()
	time.Sleep(400 * time.Millisecond)
	flushNow(t)
	ids := map[any]int{}
	g.mu.Lock()
	for _, s := range g.spans {
		if s.attrs["zoroval.observation.type"] == "tool" {
			ids[s.attrs["gen_ai.tool.call.id"]]++
		}
	}
	g.mu.Unlock()
	if ids["c1"] != 1 || ids["c9"] != 1 || ids[nil] != 1 || len(ids) != 3 {
		t.Error(ids)
	}
}

// An older call that was never run must not be taken for the one in a reply that is still being read.
func TestToolRunIgnoresOlderCall(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	id := "old"
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"model":"m","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"%s","function":{"name":"pay","arguments":"{\"to\":\"%s\"}"}}]}}]}`, id, id)
	})
	hc := &http.Client{Transport: Transport(nil)}
	chat := Conversation(context.Background(), "pay")
	ctx, turn := StartTurn(chat, "first")
	_, _ = post(t, hc, ctx, url+"/v1/chat/completions", `{"model":"m","messages":[]}`)
	turn.End() // "old" is never run

	id = "new"
	ctx, turn = StartTurn(chat, "second")
	req, _ := http.NewRequestWithContext(ctx, "POST", url+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, run := StartTool(ctx, "pay", `{"to":"new"}`)
	run.End()
	time.Sleep(50 * time.Millisecond)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	turn.End()
	time.Sleep(400 * time.Millisecond)
	flushNow(t)
	if got := g.named(t, "execute_tool pay").attrs["gen_ai.tool.call.id"]; got != "new" {
		t.Error("linked to", got)
	}
}

func TestRetriesAreOneCall(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	try := 0
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		if try++; try < 3 {
			w.WriteHeader(529)
			return
		}
		_, _ = io.WriteString(w, chatReply)
	})
	hc := &http.Client{Transport: Transport(nil)}
	send := func(body string, attempt int) {
		req, _ := http.NewRequest("POST", url+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("X-Stainless-Retry-Count", fmt.Sprint(attempt))
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	for i := 0; i < 3; i++ {
		send(`{"model":"flaky","messages":[]}`, i)
		time.Sleep(20 * time.Millisecond)
	}
	try = 0
	send(`{"model":"dead","messages":[]}`, 0)
	flushNow(t)
	g.mu.Lock()
	defer g.mu.Unlock()
	names := map[string]int{}
	for _, s := range g.spans {
		names[s.name+" "+s.status]++
	}
	if names["chat flaky "] != 1 || names["chat dead InternalServerError: 529"] != 1 || len(names) != 2 {
		t.Error(names)
	}
	if s := Status(); s.Waiting != 0 || s.Sent != 2 {
		t.Error(s)
	}
}

func TestStreamClosedEarly(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"part\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	hc := &http.Client{Transport: Transport(nil)}
	for _, how := range []string{"close", "cancel"} {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "POST", url+"/v1/chat/completions", strings.NewReader(`{"model":"`+how+`","stream":true,"messages":[]}`))
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = resp.Body.Read(make([]byte, 4096))
		if how == "cancel" {
			cancel()
			_, _ = io.Copy(io.Discard, resp.Body)
		}
		resp.Body.Close()
		cancel()
	}
	flushNow(t)
	for _, how := range []string{"close", "cancel"} {
		s := g.named(t, "chat "+how)
		if s.status != "" || !strings.Contains(fmt.Sprint(s.attrs["gen_ai.output.messages"]), "part") {
			t.Error(how, s)
		}
	}
	if used := active.Load().budget.used.Load(); used != 0 {
		t.Error("captured bytes not given back:", used)
	}
}

// The way the guide says to stop a server: nothing captured is lost when the process gets SIGTERM.
func TestStopSignalLosesNothing(t *testing.T) {
	g := newGateway(t)
	url := provider(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, chatReply) })
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "ZOROVAL_STOP_TEST="+url, "ZOROVAL_INGEST_URL="+g.URL, "ZOROVAL_INGEST_KEY="+testKey)
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	text, _ := io.ReadAll(out)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	var calls int
	_, _ = fmt.Sscan(string(text), &calls)
	g.mu.Lock()
	defer g.mu.Unlock()
	if calls < 10 || len(g.spans) != calls {
		t.Errorf("%d calls made, %d arrived", calls, len(g.spans))
	}
}

func TestOpenAICompatibleReasoningAndGroqUsage(t *testing.T) {
	g := newGateway(t)
	begin(t, g.URL)

	routes := map[string]struct {
		contentType string
		body        string
	}{
		"deepseek-whole": {
			contentType: "application/json",
			body:        `{"id":"ds_1","model":"deepseek-reasoner","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","reasoning_content":"step 1","content":"42"}}],"usage":{"prompt_tokens":10,"completion_tokens":8,"completion_tokens_details":{"reasoning_tokens":5}}}`,
		},
		"deepseek-stream": {
			contentType: "text/event-stream",
			body: strings.Join([]string{
				`data: {"id":"ds_2","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"reasoning_content":"think "}}]}`,
				`data: {"id":"ds_2","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"reasoning_content":"more"}}]}`,
				`data: {"id":"ds_2","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			}, "\n\n") + "\n\n",
		},
		"openrouter-reasoning": {
			contentType: "application/json",
			body:        `{"id":"or_1","model":"anthropic/claude-sonnet-4","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","reasoning":"plan first","content":"ok"}}],"usage":{"prompt_tokens":6,"completion_tokens":4}}`,
		},
		"openrouter-details-stream": {
			contentType: "text/event-stream",
			body: strings.Join([]string{
				`data: {"id":"or_2","model":"openai/o3","choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"alpha "}]}}]}`,
				`data: {"id":"or_2","model":"openai/o3","choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.summary","summary":"beta"}]}}]}`,
				`data: {"id":"or_2","model":"openai/o3","choices":[{"index":0,"delta":{"content":"yes"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			}, "\n\n") + "\n\n",
		},
		"groq-stream": {
			contentType: "text/event-stream",
			body: strings.Join([]string{
				`data: {"id":"gq_1","model":"llama-3.3-70b","choices":[{"index":0,"delta":{"content":"fast"}}]}`,
				`data: {"id":"gq_1","model":"llama-3.3-70b","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"x_groq":{"usage":{"prompt_tokens":7,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":1}}}}`,
				`data: [DONE]`,
			}, "\n\n") + "\n\n",
		},
	}

	hc := &http.Client{Transport: Transport(roundTrip(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		for key, resp := range routes {
			if strings.Contains(string(raw), `"`+key+`"`) {
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{resp.contentType}},
					Body:       io.NopCloser(strings.NewReader(resp.body)),
				}, nil
			}
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
	}))}

	calls := []struct {
		url  string
		body string
	}{
		{"https://api.deepseek.com/v1/chat/completions", `{"model":"deepseek-whole","messages":[{"role":"assistant","reasoning_content":"prior","content":"prev"},{"role":"user","content":"q"}]}`},
		{"https://api.deepseek.com/v1/chat/completions", `{"model":"deepseek-stream","stream":true,"messages":[{"role":"user","content":"q"}]}`},
		{"https://openrouter.ai/api/v1/chat/completions", `{"model":"openrouter-reasoning","messages":[{"role":"user","content":"q"}]}`},
		{"https://openrouter.ai/api/v1/chat/completions", `{"model":"openrouter-details-stream","stream":true,"messages":[{"role":"user","content":"q"}]}`},
		{"https://api.groq.com/openai/v1/chat/completions", `{"model":"groq-stream","stream":true,"messages":[{"role":"user","content":"q"}]}`},
	}
	for _, c := range calls {
		if _, err := post(t, hc, context.Background(), c.url, c.body); err != nil {
			t.Fatal(c.url, err)
		}
	}
	flushNow(t)

	check := func(name string, want map[string]any) {
		t.Helper()
		got := g.named(t, name).attrs
		for key, value := range want {
			if got[key] != value {
				t.Errorf("%s %s:\n got  %v\n want %v", name, key, got[key], value)
			}
		}
	}
	check("chat deepseek-whole", map[string]any{
		"gen_ai.provider.name":                 "deepseek",
		"gen_ai.input.messages":                `[{"role":"assistant","parts":[{"type":"reasoning","content":"prior"}]},{"role":"assistant","parts":[{"type":"text","content":"prev"}]},{"role":"user","parts":[{"type":"text","content":"q"}]}]`,
		"gen_ai.output.messages":               `[{"role":"assistant","parts":[{"type":"reasoning","content":"step 1"}]},{"role":"assistant","parts":[{"type":"text","content":"42"}],"finish_reason":"stop"}]`,
		"gen_ai.usage.input_tokens":            "10",
		"gen_ai.usage.output_tokens":           "8",
		"gen_ai.usage.reasoning.output_tokens": "5",
	})
	check("chat deepseek-stream", map[string]any{
		"gen_ai.provider.name":   "deepseek",
		"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"reasoning","content":"think more"}]},{"role":"assistant","parts":[{"type":"text","content":"done"}],"finish_reason":"stop"}]`,
	})
	check("chat openrouter-reasoning", map[string]any{
		"gen_ai.provider.name":   "openrouter",
		"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"reasoning","content":"plan first"}]},{"role":"assistant","parts":[{"type":"text","content":"ok"}],"finish_reason":"stop"}]`,
	})
	check("chat openrouter-details-stream", map[string]any{
		"gen_ai.provider.name":   "openrouter",
		"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"reasoning","content":"alpha beta"}]},{"role":"assistant","parts":[{"type":"text","content":"yes"}],"finish_reason":"stop"}]`,
	})
	check("chat groq-stream", map[string]any{
		"gen_ai.provider.name":                 "groq",
		"gen_ai.output.messages":               `[{"role":"assistant","parts":[{"type":"text","content":"fast"}],"finish_reason":"stop"}]`,
		"gen_ai.usage.input_tokens":            "7",
		"gen_ai.usage.output_tokens":           "3",
		"gen_ai.usage.cache_read.input_tokens": "2",
		"gen_ai.usage.reasoning.output_tokens": "1",
	})
}
