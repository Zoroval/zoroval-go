package main

import (
	"regexp"
	"strings"
	"time"
)

// Progress of a guided setup, sent only when ZOROVAL_SETUP is set. It never changes the result of a
// command: every error is ignored. Only event names and the names of libraries and servers are sent.

const progressTimeout = 2 * time.Second

var appNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+-]{0,39}$`)

func (a *app) setupCode() string { return strings.TrimSpace(a.getenv("ZOROVAL_SETUP")) }

func (a *app) progress(appURL, event string, detail object) {
	code := a.setupCode()
	if code == "" {
		return
	}
	payload := object{"code": code, "event": event}
	if detail != nil {
		payload["detail"] = detail
	}
	a.post(strings.TrimRight(appURL, "/")+"/api/agent-setup/progress", payload, progressTimeout)
}

// progressStarted sends the first event, once per run.
func (a *app) progressStarted(appURL string) {
	if !a.started {
		a.started = true
		a.progress(appURL, "started", nil)
	}
}

func (a *app) progressDetected(r *report) {
	a.progressStarted(a.appURL())
	a.progress(a.appURL(), "detected", object{"apps": appNames(r)})
}

func (a *app) progressDoctor() {
	a.progressStarted(a.appURL())
	a.progress(a.appURL(), "doctor_started", nil)
}

// appNames lists the libraries and servers in a report: names only, no paths and no values.
func appNames(r *report) []string {
	t := r.Tracing
	names := []string{}
	add := func(name string, found bool) {
		if found && len(names) < 10 && appNamePattern.MatchString(name) {
			names = append(names, name)
		}
	}
	add("openai", t.OpenAI)
	add("anthropic", t.Anthropic)
	add("gemini", t.Gemini)
	add("langfuse", t.Langfuse)
	add("otel", t.OTel != nil)
	add("openinference", len(t.OpenInference) > 0)
	add("openllmetry", len(t.OpenLLMetry) > 0)
	add("langsmith", t.LangSmith)
	for _, name := range sortedKeys(r.Servers) {
		add(name, true)
	}
	return names
}
