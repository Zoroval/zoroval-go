package chat

import (
	"context"
	"time"

	"example.com/shop/internal/claude"
	"github.com/gin-gonic/gin"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
)

type request struct {
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
}

type Service struct {
	client openai.Client
	answer responses.ResponseService
}

func New() *Service { return &Service{client: openai.NewClient()} }

func (s *Service) Handle(c *gin.Context) {
	var req request
	_ = c.BindJSON(&req)
	_ = s.reply(c.Request.Context(), req)
	_ = claude.Summarize(req.Text)
}

func (s *Service) reply(ctx context.Context, req request) error {
	if ctx == nil {
		ctx = context.Background()
	}
	remember(req.SessionID)
	_, err := s.client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{Model: "gpt-5"})
	return err
}

func (s *Service) title() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	params := responses.ResponseNewParams{Model: "gpt-5"}
	_, err := s.answer.New(ctx, params)
	return err
}

func remember(string) {}
