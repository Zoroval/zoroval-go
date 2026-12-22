// Package clienttest checks the SDK against the real client libraries. It is a module of its own, so
// apps that use the SDK do not download them.
package clienttest

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	community "github.com/sashabaranov/go-openai"
	"github.com/zoroval/zoroval-go"
)

const whole = `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-5-2026","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"It is Friday."}}],"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}}`

const streamed = `data: {"id":"chatcmpl-2","object":"chat.completion.chunk","created":1,"model":"gpt-5-2026","choices":[{"index":0,"delta":{"role":"assistant","content":"It is "}}]}

data: {"id":"chatcmpl-2","object":"chat.completion.chunk","created":1,"model":"gpt-5-2026","choices":[{"index":0,"delta":{"content":"Friday."},"finish_reason":"stop"}]}

data: [DONE]

`

func TestClients(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, streamed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, whole)
	}))
	defer provider.Close()
	var mu sync.Mutex
	var got []byte
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		raw, _ := io.ReadAll(z)
		mu.Lock()
		got = append(append(got, raw...), '\n')
		mu.Unlock()
	}))
	defer gateway.Close()

	zoroval.Init(zoroval.WithAPIKey("zv_ingest_aaaaaaaaaaaa_"+strings.Repeat("b", 32)), zoroval.WithIngestURL(gateway.URL), zoroval.WithServiceName("shop"))
	ctx := context.Background()
	official := openai.NewClient(option.WithAPIKey("x"), option.WithBaseURL(provider.URL+"/v1"), option.WithUnsafeAllowHTTP(), option.WithMiddleware(zoroval.Middleware()))
	params := openai.ChatCompletionNewParams{Model: "gpt-5", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("What day is it?")}}

	chat := zoroval.Conversation(ctx, "chat-1", zoroval.User("u1"))
	turnCtx, turn := zoroval.StartTurn(chat, "What day is it?")
	reply, err := official.Chat.Completions.New(turnCtx, params)
	if err != nil || reply.Choices[0].Message.Content != "It is Friday." {
		t.Fatal(reply, err)
	}
	turn.SetOutput(reply.Choices[0].Message.Content)
	turn.End()

	turnCtx, turn = zoroval.StartTurn(chat, "What day is it?")
	stream := official.Chat.Completions.NewStreaming(turnCtx, params)
	text := ""
	for stream.Next() {
		text += stream.Current().Choices[0].Delta.Content
	}
	if stream.Err() != nil || text != "It is Friday." {
		t.Fatal(text, stream.Err())
	}
	stream.Close()
	turn.End()

	cfg := community.DefaultConfig("x")
	cfg.BaseURL = provider.URL + "/v1"
	cfg.HTTPClient = &http.Client{Transport: zoroval.Transport(nil)}
	turnCtx, turn = zoroval.StartTurn(chat, "What day is it?")
	other, err := community.NewClientWithConfig(cfg).CreateChatCompletion(turnCtx, community.ChatCompletionRequest{
		Model: "gpt-5", Messages: []community.ChatCompletionMessage{{Role: "user", Content: "What day is it?"}}})
	if err != nil || other.Choices[0].Message.Content != "It is Friday." {
		t.Fatal(other, err)
	}
	turn.End()

	stop, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := zoroval.Shutdown(stop); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(string(got), `"name":"chat gpt-5"`); n != 3 {
		t.Fatalf("%d model calls recorded, want 3\n%s", n, got)
	}
	if n := strings.Count(string(got), `\"content\":\"It is Friday.\"`); n != 3 {
		t.Fatalf("%d answers recorded, want 3\n%s", n, got)
	}
	if path := os.Getenv("ZOROVAL_DUMP"); path != "" {
		_ = os.WriteFile(path, got, 0o600)
	}
}
