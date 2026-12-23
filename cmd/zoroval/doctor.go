package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type doctorOptions struct {
	root, envFile, ingestURL string
	timeout, wait            time.Duration
	skipTestTrace, json      bool
}

const (
	pass = "pass"
	warn = "warn"
	fail = "fail"
)

type check struct {
	Level  string `json:"level"`
	Check  string `json:"check"`
	Detail string `json:"detail"`
}

type checks []check

func (c *checks) add(level, name, format string, args ...any) {
	*c = append(*c, check{level, name, fmt.Sprintf(format, args...)})
}

func (c checks) ok() bool {
	for _, k := range c {
		if k.Level == fail {
			return false
		}
	}
	return true
}

func (a *app) doctor(o doctorOptions) int {
	a.progressDoctor()
	c := checks{}
	a.examine(o, &c)
	if o.json {
		a.printJSON(struct {
			OK     bool   `json:"ok"`
			Checks checks `json:"checks"`
		}{c.ok(), c})
	} else {
		marks := map[string]string{pass: "ok  ", warn: "warn", fail: "FAIL"}
		for _, k := range c {
			a.say("[%s] %s: %s", marks[k.Level], k.Check, k.Detail)
		}
		if c.ok() {
			a.say("Doctor: all required checks passed.")
		} else {
			a.say("Doctor: failed. Fix the FAIL lines above.")
		}
	}
	if !c.ok() {
		return 1
	}
	return 0
}

// findKey looks in the environment, then in the env file.
func (a *app) findKey(o doctorOptions) (key, source, ingestURL string) {
	ingestURL = a.getenv(urlVar)
	if key = strings.TrimSpace(a.getenv(keyVar)); key != "" {
		return key, "environment", ingestURL
	}
	path := envPath(o.root, o.envFile)
	key = envValue(path, keyVar)
	return key, filepath.Base(path), orDefault(ingestURL, envValue(path, urlVar))
}

func (a *app) examine(o doctorOptions, c *checks) {
	c.add(pass, "sdk", "%s %s", sdkName, version())
	if data, err := os.ReadFile(filepath.Join(o.root, "go.mod")); err == nil {
		for _, m := range parseGoMod(string(data)).requires {
			if lib := libraryOf(m.path); lib != "" || m.path == sdkModule || m.path == "go.opentelemetry.io/otel/sdk" {
				c.add(pass, "package "+m.path, "%s", m.version)
			}
		}
	}

	key, source, fileURL := a.findKey(o)
	if key == "" {
		c.add(fail, "key", "%s not found in the environment or %s. Run `%s login`.", keyVar, o.envFile, command)
		return
	}
	id := keyID(key)
	if id == "" {
		c.add(fail, "key", "%s (from %s) is not a Zoroval ingest key.", keyVar, source)
		return
	}
	c.add(pass, "key", "found in %s, key id %s", source, id)
	if source != "environment" {
		c.add(warn, "key loading", "the key is in %s, not in this shell's environment. Make sure the app loads that file (%s).", source, loadEnvHint)
	}

	g := gateway{app: a, url: strings.TrimRight(orDefault(o.ingestURL, orDefault(fileURL, defaultIngestURL)), "/"), key: key}
	if !ingestURLOK(g.url) {
		c.add(fail, "gateway", "refused: the ingest URL must be https (http only for localhost)")
		return
	}
	status, body := g.statusRetry("", 3)
	switch {
	case status == 401 || status == 403:
		c.add(fail, "gateway", "the gateway refused the key (%s). Run `%s login --replace` or make a new key in the app.",
			strings.TrimSpace(strconv.Itoa(status)+" "+g.message(body)), command)
		return
	case status != 200:
		c.add(fail, "gateway", "%s answered %s (%s).", g.url, statusText(status, "nothing"), g.message(body))
		return
	}
	c.add(pass, "gateway", "%s accepts the key; project %s", g.url, show(text(body, "project_key")))

	if !o.skipTestTrace && !a.testTrace(g, o.timeout, c) {
		return
	}
	a.appTraffic(g, o.wait, c)
}

// testTrace sends two turns of one conversation and waits until they are one trace.
func (a *app) testTrace(g gateway, timeout time.Duration, c *checks) bool {
	start := a.now()
	batch := newBatchID(start)
	service := orDefault(a.getenv("ZOROVAL_SERVICE_NAME"), "zoroval-doctor")
	if reason := g.send(testTraceBody(service, start), batch, start.Add(timeout)); reason != "" {
		c.add(fail, "test trace", "not accepted (%s)", reason)
		return false
	}
	c.add(pass, "test trace", "sent 2 test turns, batch %s", batch)

	query := "?batch_id=" + batch + "&since=" + since(start.Add(-time.Second))
	deadline := a.now().Add(timeout)
	var state, turns object
	lastStatus := 0
	for a.now().Before(deadline) {
		status, body := g.status(query)
		lastStatus = status
		if status == 200 {
			state, turns = child(body, "batch"), child(body, "since")
			if s := text(state, "status"); s == "done" || s == "done_with_errors" || s == "failed" {
				break
			}
		} else if !transientStatus(status) {
			break
		}
		a.sleep(500 * time.Millisecond)
	}
	result := text(state, "status")
	switch result {
	case "done":
		c.add(pass, "test trace processed", "batch %s, %.0f spans", result, number(state, "spans_received"))
	case "done_with_errors":
		detail := fmt.Sprintf("batch done_with_errors, %.0f spans", number(state, "spans_received"))
		if errs, _ := turns["errors"].([]any); len(errs) > 0 {
			parts := make([]string, 0, len(errs))
			for _, e := range errs {
				e, _ := e.(object)
				parts = append(parts, fmt.Sprintf("%s: %.0f", show(text(e, "reason_code")), number(e, "count")))
			}
			detail += " (" + strings.Join(parts, ", ") + ")"
		}
		c.add(warn, "test trace processed", "%s", detail)
	case "failed":
		c.add(fail, "test trace processed", "batch status failed")
		return false
	default:
		if result == "" && lastStatus != 200 {
			c.add(fail, "test trace processed", "status check returned %s after %.0fs", statusText(lastStatus, "no reply"), timeout.Seconds())
		} else {
			c.add(fail, "test trace processed", "batch status %s after %.0fs", show(result), timeout.Seconds())
		}
		return false
	}
	traces, _ := state["trace_ids"].([]any)
	if len(traces) == 1 && number(turns, "turns") >= 2 {
		c.add(pass, "grouping", "2 test turns with one conversation id became 1 trace")
	} else {
		c.add(fail, "grouping", "expected 1 trace from 2 turns, got %d trace ids and %.0f turns", len(traces), number(turns, "turns"))
	}
	return true
}

// appTraffic reports on traces from the app itself.
func (a *app) appTraffic(g gateway, wait time.Duration, c *checks) {
	deadline := a.now().Add(wait)
	first, recent := "", object{}
	lastStatus := 0
	for attempt := 0; ; attempt++ {
		status, body := g.status("?since=" + since(a.now().Add(-24*time.Hour)))
		lastStatus = status
		if status == 200 {
			first, recent = text(body, "first_trace_received_at"), child(body, "since")
			if first != "" || !a.now().Before(deadline) {
				break
			}
		} else if !transientStatus(status) || (wait > 0 && !a.now().Before(deadline)) || (wait <= 0 && attempt >= 2) {
			break
		}
		if wait > 0 {
			a.sleep(time.Second)
		} else {
			a.sleep(500 * time.Millisecond)
		}
	}
	switch {
	case first != "":
		c.add(pass, "first trace received", "app traces are arriving (first at %s)", first)
	case lastStatus != 200 && wait > 0:
		c.add(fail, "first trace received", "could not check app traces (%s).", statusText(lastStatus, "no reply"))
	case lastStatus != 200:
		c.add(warn, "first trace received", "could not check app traces (%s).", statusText(lastStatus, "no reply"))
	case wait > 0:
		c.add(fail, "first trace received", "no app traces yet. Run your app once, then `%s doctor --wait 60`.", command)
	default:
		c.add(warn, "first trace received", "no app traces yet. Run your app once, then `%s doctor --wait 60`.", command)
	}
	if n := number(recent, "ungrouped_turns"); n > 0 {
		c.add(warn, "grouping (app)", "%.0f turns in the last 24 h arrived ungrouped. Use %s in chat handlers and pass that ctx to the model call, so one chat is one trace.",
			n, apiConversation("chatID"))
	}
	if n := number(recent, "dropped_spans_reported"); n > 0 {
		c.add(warn, "dropped spans", "the SDK reported %.0f dropped spans in the last 24 h (queue full or failed sends).", n)
	}
	errors, _ := recent["errors"].([]any)
	for _, e := range errors {
		e, _ := e.(object)
		c.add(warn, "ingest errors", "%s: %.0f", show(text(e, "reason_code")), number(e, "count"))
	}
}

// gateway is the Zoroval server that receives traces.
type gateway struct {
	app      *app
	url, key string
}

func (g gateway) header() http.Header { return http.Header{"Authorization": {"Bearer " + g.key}} }

func (g gateway) message(body object) string {
	return orDefault(strings.ReplaceAll(text(body, "message"), g.key, "[key]"), "no message")
}

func transientStatus(status int) bool {
	return status == 0 || status == 408 || status == 429 || status >= 500
}

func (g gateway) status(query string) (int, object) {
	status, body, _ := g.app.call(http.MethodGet, g.url+"/v1/ingest/status"+query, g.header(), nil, 10*time.Second)
	return status, body
}

func (g gateway) statusRetry(query string, attempts int) (int, object) {
	var (
		status int
		body   object
		header http.Header
	)
	delay := 500 * time.Millisecond
	for i := 0; i < attempts; i++ {
		status, body, header = g.app.call(http.MethodGet, g.url+"/v1/ingest/status"+query, g.header(), nil, 10*time.Second)
		if !transientStatus(status) || i == attempts-1 {
			return status, body
		}
		wait := delay
		if n, err := strconv.Atoi(header.Get("Retry-After")); err == nil && n > 0 {
			wait = min(time.Duration(n)*time.Second, 5*time.Second)
		}
		g.app.sleep(wait)
		delay = min(2*delay, 2*time.Second)
	}
	return status, body
}

// send posts one batch and tries again until the deadline. It returns why the batch was not accepted, or
// "". Each try has the same batch id, so the gateway stores the batch once.
func (g gateway) send(body []byte, batch string, deadline time.Time) string {
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	_, _ = z.Write(body) // to memory: cannot fail
	_ = z.Close()
	reason := "no time left"
	for delay := 500 * time.Millisecond; ; delay = min(2*delay, 10*time.Second) {
		left := deadline.Sub(g.app.now())
		if left <= 0 {
			return reason
		}
		header := g.header()
		header.Set("Content-Type", "application/json")
		header.Set("Content-Encoding", "gzip")
		header.Set("X-Zoroval-Batch-Id", batch)
		status, reply, answer := g.app.call(http.MethodPost, g.url+"/v1/traces", header, zipped.Bytes(), min(left, 30*time.Second))
		if status >= 200 && status < 300 {
			rejected := fmt.Sprint(child(reply, "partialSuccess")["rejectedSpans"]) // a number or a string
			if n, err := strconv.ParseFloat(rejected, 64); err == nil && n > 0 {
				return fmt.Sprintf("%s spans rejected", rejected)
			}
			return ""
		}
		reason = statusText(status, "no reply") + " " + g.message(reply)
		if !transientStatus(status) {
			return reason
		}
		wait := delay
		if n, err := strconv.Atoi(answer.Get("Retry-After")); err == nil && n > 0 {
			wait = time.Duration(min(n, 3600)) * time.Second
		}
		if g.app.now().Add(wait).After(deadline) {
			return reason
		}
		g.app.sleep(wait)
	}
}

func statusText(status int, none string) string {
	if status == 0 {
		return none
	}
	return strconv.Itoa(status)
}

func since(t time.Time) string {
	return url.QueryEscape(t.UTC().Format("2006-01-02T15:04:05.000000Z"))
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func formatUUID(b [16]byte, version byte) string {
	b[6], b[8] = b[6]&0x0f|version<<4, b[8]&0x3f|0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// newBatchID is a version 7 UUID: the time in milliseconds, then random bits.
func newBatchID(now time.Time) string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:], uint64(now.UnixMilli())<<16)
	_, _ = rand.Read(b[6:])
	return formatUUID(b, 7)
}

// testTraceBody is an OTLP trace request in JSON: two turns with one conversation id, each with a step.
// The turns have different trace ids, as two requests of one chat do.
func testTraceBody(service string, now time.Time) []byte {
	str := func(key, value string) object { return object{"key": key, "value": object{"stringValue": value}} }
	var b [16]byte
	_, _ = rand.Read(b[:])
	conversation := "zoroval-doctor-" + formatUUID(b, 4)
	at := func(ms int) string {
		return strconv.FormatInt(now.Add(time.Duration(ms)*time.Millisecond).UnixNano(), 10)
	}
	var spans []object
	for i := 0; i < 2; i++ {
		trace, turn := randomHex(16), randomHex(8)
		span := func(id, parent, name, kind string, start, end int, more ...object) object {
			s := object{
				"traceId": trace, "spanId": id, "name": name, "kind": 1,
				"startTimeUnixNano": at(start), "endTimeUnixNano": at(end),
				"attributes": append([]object{
					str("zoroval.observation.type", kind),
					str("zoroval.conversation.id", conversation),
					str("gen_ai.conversation.id", conversation),
					{"key": "zoroval.test", "value": object{"boolValue": true}},
				}, more...),
			}
			if parent != "" {
				s["parentSpanId"] = parent
			}
			return s
		}
		t := -20 + 10*i
		spans = append(spans,
			span(randomHex(8), turn, "zoroval doctor step", "step", t+1, t+4),
			span(turn, "", "zoroval doctor turn", "turn", t, t+5,
				str("zoroval.grouping", "explicit"),
				str("zoroval.input", fmt.Sprintf(`"zoroval doctor test turn %d"`, i+1)),
				str("zoroval.output", `"Your Zoroval Go setup is connected. This test trace clears once live conversations arrive."`)))
	}
	body, _ := json.Marshal(object{"resourceSpans": []object{{
		"resource":   object{"attributes": []object{str("service.name", service), str("zoroval.sdk.name", sdkName), str("zoroval.sdk.version", version())}},
		"scopeSpans": []object{{"scope": object{"name": "zoroval", "version": version()}, "spans": spans}},
	}}}) // strings and maps: cannot fail
	return body
}
