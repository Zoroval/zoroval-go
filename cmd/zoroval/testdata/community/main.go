package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"

	"github.com/joho/godotenv"
	"github.com/sashabaranov/go-openai"
	"github.com/zoroval/zoroval-go"
	"google.golang.org/genai"
)

type bot struct {
	ai   *openai.Client
	chat *genai.Chat
}

func main() {
	_ = godotenv.Load()
	zoroval.Init()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	b := &bot{ai: newAI()}
	gemini, _ := genai.NewClient(ctx, &genai.ClientConfig{})
	b.chat, _ = gemini.Chats.Create(ctx, "gemini-3-pro", nil, nil)
	server := &http.Server{Addr: ":8080"}
	go server.ListenAndServe()
	<-ctx.Done()
	server.Shutdown(context.Background())
}

func newAI() *openai.Client {
	cfg := openai.DefaultConfig(os.Getenv("OPENAI_API_KEY"))
	cfg.HTTPClient = &http.Client{Transport: zoroval.Transport(nil)}
	return openai.NewClientWithConfig(cfg)
}

func (b *bot) onMessage(ctx context.Context, chatID int64, text string) {
	b.ai.CreateChatCompletion(ctx, openai.ChatCompletionRequest{Model: "gpt-5"})
	b.chat.SendMessage(ctx, genai.Part{Text: text})
	b.notify().SendMessage(ctx, text)
}

func (b *bot) notify() interface {
	SendMessage(context.Context, string)
} {
	return nil
}
