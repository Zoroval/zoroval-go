package claude

import (
	"context"

	claude "github.com/anthropics/anthropic-sdk-go"
)

var client = claude.NewClient()

func Summarize(text string) error {
	stream := client.Messages.NewStreaming(context.TODO(), claude.MessageNewParams{Model: "claude-sonnet-5-6"})
	return stream.Err()
}
