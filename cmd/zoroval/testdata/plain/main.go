package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
)

const chatURL = "https://api.openai.com/v1/chat/completions"

type client struct {
	base string
	http *http.Client
}

func main() {
	c := &client{base: "https://api.anthropic.com"}
	c.claude(context.Background(), nil)
}

func (c *client) openAI(ctx context.Context, body []byte) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, bytes.NewReader(body))
	c.http.Do(req)
}

func (c *client) claude(ctx context.Context, body []byte) {
	req, _ := http.NewRequest("POST", c.base+"/v1/messages", bytes.NewReader(body))
	c.http.Do(req.WithContext(ctx))
}

func (c *client) gemini(body []byte) {
	url := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent?key=%s", "gemini-3-pro", os.Getenv("GEMINI_API_KEY"))
	http.Post(url, "application/json", bytes.NewReader(body))
}

func (c *client) helper(ctx context.Context, body []byte) {
	c.send(ctx, "https://api.openai.com/v1/responses", body)
}

func (c *client) send(ctx context.Context, url string, body []byte) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	c.http.Do(req)
}

func (c *client) unrelated(ctx context.Context) {
	http.NewRequestWithContext(ctx, http.MethodGet, chatURL, nil)
	http.NewRequestWithContext(ctx, http.MethodPost, "https://api.example.com/v1/messages", nil)
	http.HandleFunc("/v1/chat/completions", nil)
}
