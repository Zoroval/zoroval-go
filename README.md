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
| `google.golang.org/genai`, Vertex AI | the same `HTTPClient`, then `config.UseDefaultCredentials()` before `genai.NewClient(ctx, config)` (a custom `HTTPClient` disables automatic ADC lookup) |
| Your own `net/http` calls | the same `http.Client` as `go-openai` |

`zoroval.Transport(base)` keeps your own transport settings when you pass one.

## Stop your server cleanly

Go does not run deferred functions on OS termination signals (such as SIGTERM during deploys). Call `zoroval.Shutdown(ctx)` after your server finishes in-flight requests to flush pending traces (respects the context deadline, defaulting to 5 seconds if none is set).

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
| `Conversation(ctx, id, User(...), Tags(...), RunKind(...))` | Every turn and call under this context joins one trace. |
| `StartTurn(ctx, input)` | One user turn. |
| `StartTrace(ctx, name)` | One run of an agent or job that is not a chat. |
| `StartStep(ctx, name)` | A piece of work inside it. |
| `StartTool(ctx, name, arguments)` | One tool run. It is linked to the model's tool call. |
| `Automated(ctx)`, `Scheduled(ctx)` | Marks spans and model calls under this context with `zoroval.run.kind = "automated"`. |
| `Ignore(ctx)` | Suppresses tracing for model calls and observations under this context, even inside a conversation. |
| `Flush(ctx)`, `Shutdown(ctx)` | Send what is waiting. |
| `Status()` | How many spans were sent, dropped, and skipped. |

Settings: `ZOROVAL_INGEST_KEY`, `ZOROVAL_SERVICE_NAME`, `ZOROVAL_ENVIRONMENT`, `ZOROVAL_RELEASE`, `ZOROVAL_SAMPLE_RATE`, `ZOROVAL_ENABLED`, `ZOROVAL_CAPTURE_UNGROUPED`, `ZOROVAL_HASH_USER_ID`, `ZOROVAL_USER_ID_SALT`, or the matching `With...` option.

### Grouping and background calls

- **User chat calls:** wrap with `zoroval.Conversation(ctx, chatID)` and pass that `ctx` to the model call.
- **Non-chat jobs:** wrap with `zoroval.StartTrace(ctx, name)` and pass that `ctx` to the model call.
- **Internal background helpers** (title generators, intent routers, topic workers): pass `zoroval.Ignore(ctx)` (for example, `zoroval.Ignore(context.WithoutCancel(ctx))`) or use an untraced client. `Ignore` is sticky and takes precedence over any active `Conversation` or parent span.

By default, ungrouped model calls are still recorded (`ZOROVAL_CAPTURE_UNGROUPED=true`). To opt in to strict mode and skip model calls that have no active `Conversation`, parent span, or OpenAI Responses grouping field (`conversation`, `conversation.id`, or `previous_response_id`), pass `zoroval.WithCaptureUngrouped(false)` or set `ZOROVAL_CAPTURE_UNGROUPED=false`. Skipped calls are counted in `Status().SkippedUngrouped`.

### Automated runs

To separate scheduled jobs, synthetic checks, or other automated runs from live user traffic, mark the context with `zoroval.Automated(ctx)` (or `zoroval.Scheduled(ctx)`) or set a process default with `zoroval.WithRunKind("automated")`:

```go
ctx, trace := zoroval.StartTrace(zoroval.Automated(ctx), "nightly-digest")
defer trace.End()
```

```go
zoroval.Init(zoroval.WithRunKind("automated")) // accepts "automated", "scheduled", or "test"
```

Accepted values (`"automated"`, `"scheduled"`, `"test"`) normalize case-insensitively to `zoroval.run.kind = "automated"`, which propagates onto child spans and model calls without setting `zoroval.test` (reserved for `zoroval doctor`). Passing `Tags("automated")`, `Tags("scheduled")`, or `Tags("test")` on `Conversation` sets the same attribute. Unknown or empty values are ignored.

## Performance and reliability

Tracing is non-blocking and fail-open. On the request path, the SDK only buffers request and response bytes in memory; parsing, redaction, and HTTP delivery run in background goroutines with bounded CPU and memory. Under sustained backpressure or network outages, excess traces are dropped rather than blocking your app, and counted in `Status().Dropped`.

Each model call span records `zoroval.sdk.overhead_us` (microseconds spent in the SDK on the call path). To benchmark in-call overhead in your own environment, run:

```bash
go test -run xxx -bench InsideCall .
```

## Privacy

Prompts, outputs, and tool calls are sent as captured unless redaction is enabled. Binary media (images, audio, and files) is never uploaded; only a placeholder and URL (if present) are recorded.

`zoroval.Init(zoroval.WithBasicRedaction())` redacts common sensitive patterns in-process before data leaves your app: payment cards, email addresses, phone numbers, Aadhaar and PAN numbers, and known API keys or tokens. Pattern-based redaction does not detect arbitrary names or street addresses and may miss non-standard formats.

For custom rules, pass `zoroval.WithRedactFunc(fn)`. It runs on every text field; if it panics, that field is omitted rather than sent raw.

User IDs are sent as provided by default (hashing is off by default). When no explicit `zoroval.User(id)` is set on the conversation, the SDK falls back to OpenAI `user` or `safety_identifier`, or Anthropic `metadata.user_id`, from the request body. To hash user IDs locally before they leave your app, enable `zoroval.WithHashUserID()` (or `ZOROVAL_HASH_USER_ID=true`), which computes a deterministic HMAC-SHA256 prefix (`u_<16 hex>`). Set an optional independent salt with `zoroval.WithUserIDSalt(salt)` (or `ZOROVAL_USER_ID_SALT`); the salt defaults to `zoroval:user_id:v1` and is never derived from your ingest key. Already-hashed `u_<16 hex>` values pass through unchanged. Conversation IDs, tags, and span names are sent as provided.

## License

Apache-2.0. See [LICENSE](LICENSE).
