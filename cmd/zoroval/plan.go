package main

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// The SDK calls that the texts of this command name.
const (
	apiInit       = "zoroval.Init()"
	apiShutdown   = "zoroval.Shutdown(ctx)"
	apiFlush      = "zoroval.Flush(ctx)"
	apiMiddleware = "option.WithMiddleware(zoroval.Middleware())"
	apiTransport  = "zoroval.Transport(nil)"
	apiHTTPClient = "&http.Client{Transport: zoroval.Transport(nil)}"
	apiStartTurn  = "ctx, turn := zoroval.StartTurn(ctx, input)"
	apiEndTurn    = "turn.SetOutput(answer)` and `turn.End()"

	shutdownAdvice = "Catch the stop signal with signal.NotifyContext, stop the server, then call `" + apiShutdown + "` with a new context that has a few seconds of timeout."
)

func apiConversation(id string) string { return "`ctx = zoroval.Conversation(ctx, " + id + ")`" }

// places lists up to three positions in the code.
func places(all []string) string {
	if len(all) > 3 {
		return strings.Join(all[:3], ", ") + fmt.Sprintf(" and %d more", len(all)-3)
	}
	return strings.Join(all, ", ")
}

// chatIDChoice picks the candidate closest to a model call that the code can use as it is.
func (r *report) chatIDChoice() *chatID {
	var best *chatID
	bestScore := -1
	for i := range r.ChatIDCandidates {
		c := &r.ChatIDCandidates[i]
		score := 0
		for _, call := range r.LLMCalls {
			switch {
			case c.fn != "" && c.fn == call.fn:
				score = max(score, 3)
			case c.File == call.File:
				score = max(score, 2)
			case path.Dir(c.File) == path.Dir(call.File):
				score = max(score, 1)
			}
		}
		if c.expr != "" {
			score += 4
		}
		if score > bestScore {
			best, bestScore = c, score
		}
	}
	return best
}

func (r *report) plan() {
	add := func(format string, args ...any) { r.Plan = append(r.Plan, fmt.Sprintf(format, args...)) }
	t := r.Tracing
	if t.OpenAI || t.Anthropic || t.Gemini || len(t.Frameworks) > 0 {
		r.planCode(add)
	}
	if !strings.HasPrefix(r.Env.Key, "present") {
		add("For local setup, run `%s login`. It writes the key to .env, which must be git-ignored.", command)
	}
	add("Verify the connection with `%s doctor`.", command)
	if len(r.DeployFiles) > 0 {
		add("For an authorized production deployment to the same Zoroval project and ingest endpoint, use the host's configured `%s`. "+
			"If it is missing, transfer the verified key from `.env` through the host's secret or environment variable interface "+
			"without printing or committing it. Mint a new key only if the user explicitly requests a separate production key or a "+
			"different Zoroval project.", keyVar)
	}
}

func (r *report) planCode(add func(string, ...any)) {
	if _, ok := r.Packages["go"][sdkModule]; !ok {
		where := ""
		if len(r.EntryPoints) > 0 {
			where = " in the module of " + r.EntryPoints[0].File
		}
		add("Add the SDK%s: `go get %s`.", where, sdkModule)
	}
	entry := "the app's main function"
	var first *entryPoint
	if len(r.EntryPoints) > 0 {
		first = &r.EntryPoints[0]
		entry = fmt.Sprintf("main in %s:%d", first.File, first.Line)
	}
	if !r.signaled("zoroval_init") {
		add("Call `%s` at the start of %s, after the env file is loaded and before the first model call.", apiInit, entry)
	}
	if !r.Env.DotenvLoader {
		add("Go does not read .env files by itself. If the app has no other way to get `%s` locally, load .env before `%s`, "+
			"for example with `_ = godotenv.Load()` from github.com/joho/godotenv. Production gets the key from the host.", keyVar, apiInit)
	}

	// How each library takes the tracing, and where its clients are made.
	uses := map[string][]string{}
	untraced := map[string][]string{}
	for _, c := range r.LLMCalls {
		uses[c.Library] = append(uses[c.Library], fmt.Sprintf("%s:%d", c.File, c.Line))
	}
	for _, c := range r.Clients {
		uses[c.Library] = append(uses[c.Library], "")
		if !c.Traced {
			untraced[c.Library] = append(untraced[c.Library], fmt.Sprintf("%s:%d", c.File, c.Line))
		}
	}
	made := map[string]bool{}
	for _, c := range r.Clients {
		made[c.Library] = true
	}
	for _, step := range []struct{ library, text string }{
		{openAIOfficial, "OpenAI client: pass `" + apiMiddleware + "` to `openai.NewClient`"},
		{anthropicOfficial, "Anthropic client: pass `" + apiMiddleware + "` to `anthropic.NewClient`"},
		{openAICommunity, "go-openai client: set `cfg.HTTPClient = " + apiHTTPClient + "` on the `openai.DefaultConfig` value and make the client with `openai.NewClientWithConfig(cfg)`"},
		{googleGenAI, "Gemini client: set `HTTPClient: " + apiHTTPClient + "` in the `genai.ClientConfig`. On Vertex AI, also call `UseDefaultCredentials()` on that config before `genai.NewClient`, because a client of your own has no Google credentials"},
	} {
		if len(uses[step.library]) == 0 || made[step.library] && len(untraced[step.library]) == 0 {
			continue
		}
		where := " where the client is made"
		if made[step.library] {
			where = " (" + places(untraced[step.library]) + ")"
		}
		add("%s%s.", step.text, where)
	}
	if calls := uses["net/http"]; len(calls) > 0 {
		add("Plain HTTP calls (%s): send them with `%s`. If the app already has an http.Client, wrap its transport: "+
			"`client.Transport = zoroval.Transport(client.Transport)`.", places(calls), apiHTTPClient)
	}

	if !r.signaled("zoroval_conversation") {
		if c := r.chatIDChoice(); c != nil {
			add("In each chat turn, before the model call: %s, then `%s`, and pass that ctx to the model call. At the end: `%s`. (Candidate at %s:%d.)",
				apiConversation(orDefault(c.expr, "chatID")), apiStartTurn, apiEndTurn, c.File, c.Line)
		} else {
			add("In each chat turn, before the model call: %s, then `%s`, and pass that ctx to the model call. At the end: `%s`. "+
				"No conversation id was found, so ask the developer which variable is the chat id.", apiConversation("chatID"), apiStartTurn, apiEndTurn)
		}
	}
	var bare []string
	for _, w := range r.Warnings {
		if w.Kind == "no_chat_context" {
			bare = append(bare, fmt.Sprintf("%s:%d", w.File, w.Line))
		}
	}
	if len(bare) > 0 {
		add("Review model calls using an empty context at %s: pass the chat ctx for user chat calls, wrap non-chat jobs with `zoroval.StartTrace(ctx, name)`, or use `zoroval.Ignore(ctx)` / an untraced client for internal background helpers (title generators, intent routers, topic workers).", places(bare))
	}

	if len(r.Serverless) > 0 && !r.signaled("zoroval_flush") {
		add("Call `%s` at the end of each serverless handler.", apiFlush)
	}
	missing := []string{}
	for _, e := range r.EntryPoints {
		if (e.model || !slices.ContainsFunc(r.EntryPoints, func(e entryPoint) bool { return e.model })) &&
			(e.Kind == "server" || e.Kind == "script") && !e.shutdown {
			how := fmt.Sprintf("%s: call `%s` before main returns", e.File, apiShutdown)
			if e.Kind == "server" {
				how = fmt.Sprintf("%s: call `%s` after the server has stopped, with a new context that has a few seconds of timeout", e.File, apiShutdown)
				if !e.handles {
					how = fmt.Sprintf("%s: the server has no shutdown handling. %s", e.File, strings.TrimSuffix(shutdownAdvice, "."))
				}
			}
			missing = append(missing, how)
		}
	}
	for _, how := range missing[:min(3, len(missing))] {
		add("%s.", how)
	}
}
