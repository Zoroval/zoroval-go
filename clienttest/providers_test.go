package clienttest

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	anthropicoption "github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/zoroval/zoroval-go"
	"golang.org/x/oauth2"
	"google.golang.org/genai"
)

// gateway starts tracing and returns a function that stops it and gives back everything sent.
func gateway(t *testing.T) func() string {
	var mu sync.Mutex
	var got strings.Builder
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		raw, _ := io.ReadAll(z)
		mu.Lock()
		got.Write(raw)
		mu.Unlock()
	}))
	t.Cleanup(s.Close)
	zoroval.Init(zoroval.WithAPIKey("zv_ingest_aaaaaaaaaaaa_"+strings.Repeat("b", 32)), zoroval.WithIngestURL(s.URL))
	return func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := zoroval.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return got.String()
	}
}

func want(t *testing.T, sent string, counts map[string]int) {
	t.Helper()
	for text, n := range counts {
		if got := strings.Count(sent, text); got != n {
			t.Errorf("%q sent %d times, want %d\n%.3000s", text, got, n, sent)
		}
	}
}

func TestAnthropicClient(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, e := range [][2]string{
				{"message_start", `{"type":"message_start","message":{"id":"m2","type":"message","role":"assistant","model":"claude-x","content":[],"usage":{"input_tokens":3,"output_tokens":1}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"It is Friday."}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`},
				{"message_stop", `{"type":"message_stop"}`},
			} {
				_, _ = io.WriteString(w, "event: "+e[0]+"\ndata: "+e[1]+"\n\n")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m1","type":"message","role":"assistant","model":"claude-x","stop_reason":"end_turn","content":[{"type":"text","text":"It is Friday."}],"usage":{"input_tokens":3,"output_tokens":4}}`)
	}))
	defer provider.Close()
	stop := gateway(t)
	client := anthropic.NewClient(anthropicoption.WithAPIKey("x"), anthropicoption.WithBaseURL(provider.URL), anthropicoption.WithMiddleware(zoroval.Middleware()))
	params := anthropic.MessageNewParams{Model: "claude-x", MaxTokens: 20, Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("What day is it?"))}}
	ctx := zoroval.Conversation(context.Background(), "chat-a")
	reply, err := client.Messages.New(ctx, params)
	if err != nil || reply.Content[0].Text != "It is Friday." {
		t.Fatal(reply, err)
	}
	stream := client.Messages.NewStreaming(ctx, params)
	events := 0
	for stream.Next() {
		events++
	}
	if stream.Err() != nil || events < 5 {
		t.Fatal(events, stream.Err())
	}
	stream.Close()
	want(t, stop(), map[string]int{`"name":"chat claude-x"`: 2, `\"content\":\"It is Friday.\"`: 2, `\"content\":\"What day is it?\"`: 2, `"stringValue":"anthropic"`: 2})
}

func TestGeminiClient(t *testing.T) {
	const reply = `{"candidates":[{"content":{"role":"model","parts":[{"text":"It is Friday."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4},"modelVersion":"gemini-3"}`
	var signedIn string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			signedIn = auth
		}
		if strings.Contains(r.URL.Path, "stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+reply+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	defer provider.Close()
	stop := gateway(t)
	ctx := zoroval.Conversation(context.Background(), "chat-g")
	for _, cfg := range []*genai.ClientConfig{
		{Backend: genai.BackendGeminiAPI, APIKey: "x", HTTPClient: &http.Client{Transport: zoroval.Transport(nil)}},
		// Vertex AI: the sign-in goes around our transport, as with google.DefaultTokenSource.
		{Backend: genai.BackendVertexAI, Project: "p", Location: "l", HTTPClient: &http.Client{Transport: &oauth2.Transport{
			Source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}), Base: zoroval.Transport(nil)}}},
	} {
		cfg.HTTPOptions.BaseURL = provider.URL
		client, err := genai.NewClient(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		r, err := client.Models.GenerateContent(ctx, "gemini-3", genai.Text("What day is it?"), nil)
		if err != nil || r.Text() != "It is Friday." {
			t.Fatal(r, err)
		}
		for r, err := range client.Models.GenerateContentStream(ctx, "gemini-3", genai.Text("What day is it?"), nil) {
			if err != nil || r.Text() != "It is Friday." {
				t.Fatal(r, err)
			}
		}
	}
	if signedIn != "Bearer tok" {
		t.Error("the Vertex sign-in was lost")
	}
	sent := stop()
	want(t, sent, map[string]int{`"name":"chat gemini-3"`: 4, `\"content\":\"It is Friday.\"`: 4, `\"content\":\"What day is it?\"`: 4})
	if strings.Contains(sent, "Bearer") {
		t.Error("a credential was sent")
	}
}

func TestOpenAIRetryIsOneCall(t *testing.T) {
	tries := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tries++; tries == 1 {
			w.Header().Set("Retry-After-Ms", "20")
			w.WriteHeader(429)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, whole)
	}))
	defer provider.Close()
	stop := gateway(t)
	client := openai.NewClient(option.WithAPIKey("x"), option.WithBaseURL(provider.URL+"/v1"), option.WithUnsafeAllowHTTP(), option.WithMiddleware(zoroval.Middleware()))
	_, err := client.Chat.Completions.New(context.Background(), openai.ChatCompletionNewParams{Model: "gpt-5", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")}})
	if err != nil || tries != 2 {
		t.Fatal(tries, err)
	}
	want(t, stop(), map[string]int{`"name":"chat gpt-5"`: 1, `RateLimitError`: 0})
}
