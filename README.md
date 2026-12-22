# zoroval-go

The Zoroval Go SDK. It sends your LLM app's traces to Zoroval as whole conversations.

- Works with the official OpenAI and Anthropic clients, Google's `genai`, `go-openai`, and any client that takes an `*http.Client`.
- One trace per conversation.
- Model calls never wait for Zoroval. If Zoroval is slow or down, traces are dropped, not your requests.
- No dependencies outside the standard library.

## Install and set up

```bash
go get github.com/zoroval/zoroval-go
go run github.com/zoroval/zoroval-go/cmd/zoroval@latest login    # opens the browser; writes your key to the git-ignored .env
go run github.com/zoroval/zoroval-go/cmd/zoroval@latest doctor   # checks that a trace arrived
```

Go does not read `.env` by itself. Load it at startup, or set `ZOROVAL_INGEST_KEY` in the environment.

## Use

```go
func main() {
	zoroval.Init() // reads ZOROVAL_INGEST_KEY

	client := openai.NewClient(option.WithMiddleware(zoroval.Middleware()))
	// ...
}

func reply(ctx context.Context, client openai.Client, chatID, userID, text string) (string, error) {
	ctx = zoroval.Conversation(ctx, chatID, zoroval.User(userID))
	ctx, turn := zoroval.StartTurn(ctx, text)
	defer turn.End()

	r, err := client.Chat.Completions.New(ctx, params(text)) // pass ctx on: it carries the conversation
	if err != nil {
		turn.SetError(err)
		return "", err
	}
	answer := r.Choices[0].Message.Content
	turn.SetOutput(answer)
	return answer, nil
}
```

| Client | Connect it with |
|---|---|
| `openai-go`, `anthropic-sdk-go` | `option.WithMiddleware(zoroval.Middleware())` |
| `go-openai` | `config.HTTPClient = &http.Client{Transport: zoroval.Transport(nil)}` |
| `google.golang.org/genai`, Gemini API | `HTTPClient: &http.Client{Transport: zoroval.Transport(nil)}` |
| `google.golang.org/genai`, Vertex AI | `HTTPClient: &http.Client{Transport: &oauth2.Transport{Source: tokens, Base: zoroval.Transport(nil)}}`, with `tokens` from `google.DefaultTokenSource(ctx, "https://www.googleapis.com/auth/cloud-platform")` |
| Your own `net/http` calls | the same `http.Client` as `go-openai` |

`zoroval.Transport(base)` keeps your own transport settings when you pass one.

## Stop your server cleanly

Go does not run `defer` when a process is stopped by a signal, as happens on every deploy. Call `zoroval.Shutdown` after the server has finished its last request. It waits at most 5 seconds.

```go
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
defer stop()
go server.ListenAndServe()
<-ctx.Done()

wait, cancel := context.WithTimeout(context.Background(), 20*time.Second)
defer cancel()
server.Shutdown(wait)
zoroval.Shutdown(wait)
```

## API

| Call | What it does |
|---|---|
| `Init(options...)` | Starts tracing. Without a key it does nothing. Safe to call twice. |
| `Conversation(ctx, id, User(...), Tags(...))` | Every turn and call under this context joins one trace. |
| `StartTurn(ctx, input)` | One user turn. |
| `StartTrace(ctx, name)` | One run of an agent or job that is not a chat. |
| `StartStep(ctx, name)` | A piece of work inside it. |
| `StartTool(ctx, name, arguments)` | One tool run. It is linked to the model's tool call. |
| `Flush(ctx)`, `Shutdown(ctx)` | Send what is waiting. |
| `Status()` | How many spans were sent and dropped. |

Settings: `ZOROVAL_INGEST_KEY`, `ZOROVAL_SERVICE_NAME`, `ZOROVAL_ENVIRONMENT`, `ZOROVAL_RELEASE`, `ZOROVAL_SAMPLE_RATE`, `ZOROVAL_ENABLED`, or the matching `With...` option.

## Speed

During a model call the SDK copies the bytes that pass and hands them to a background worker. On a laptop that takes about 0.01 ms for a 100 KB prompt and 0.06 ms for 1 MB. Reading, redaction and sending happen in the background, within a tenth of the CPU your app may use. When more arrives than that can handle for long, traces are dropped and counted in `Status().Dropped`.

Each model call's span carries `zoroval.sdk.overhead_us`, the time the SDK took inside that call.

Measure it yourself: `go test -run xxx -bench InsideCall .`

## Privacy

Prompts, outputs and tool calls are sent as they are unless you turn on redaction. Images, audio and files are not sent, only a placeholder and the link when there is one.

`zoroval.Init(zoroval.WithBasicRedaction())` replaces payment card numbers, email addresses, phone numbers, Aadhaar and PAN numbers, and API keys with labels before anything leaves your app. It matches patterns, so it can miss a value written in an unusual way. It does not find names or addresses.

`zoroval.WithRedactFunc(fn)` runs your own function on every text. If it panics, that field is not sent.

User ids, conversation ids, tags and span names are sent as you set them.

## License

Apache-2.0. See [LICENSE](LICENSE).
