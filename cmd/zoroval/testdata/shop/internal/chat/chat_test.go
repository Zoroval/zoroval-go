package chat

import (
	"context"

	"github.com/openai/openai-go/v3"
)

func example() {
	client := openai.NewClient()
	client.Chat.Completions.New(context.Background(), openai.ChatCompletionNewParams{})
}
