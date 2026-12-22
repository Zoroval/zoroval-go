package main

import (
	"context"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/openai/openai-go"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var client = openai.NewClient()

func main() {
	otel.SetTracerProvider(sdktrace.NewTracerProvider())
	lambda.Start(handle)
}

func handle(ctx context.Context, event map[string]string) (string, error) {
	conversationID := event["conversation_id"]
	reply, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{User: openai.String(conversationID)})
	return reply.ID, err
}
