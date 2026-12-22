package main

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// fakeGateway plays the server that receives traces.
type fakeGateway struct {
	t          *testing.T
	refuse     int
	sends      []int // statuses for the first sends; then 200
	batches    []string
	trace      object
	status     string
	traceIDs   []string
	since      object
	first      any
	asked      int
	firstAfter int // the app's first trace is there after this many questions
	events     []string
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, o object) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(o)
	}
	if r.URL.Path == "/api/agent-setup/progress" {
		var body object
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.events = append(g.events, text(body, "event"))
		reply(410, nil)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testKey {
		g.t.Errorf("no key in the request to %s", r.URL.Path)
	}
	if g.refuse != 0 {
		reply(g.refuse, object{"message": "key_revoked"})
		return
	}
	switch {
	case r.URL.Path == "/v1/traces":
		g.batches = append(g.batches, r.Header.Get("X-Zoroval-Batch-Id"))
		if n := len(g.batches); n <= len(g.sends) {
			reply(g.sends[n-1], object{"message": "try later"})
			return
		}
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			g.t.Error(err)
			return
		}
		if err := json.NewDecoder(z).Decode(&g.trace); err != nil {
			g.t.Error(err)
		}
		reply(200, object{})
	case r.URL.Query().Get("batch_id") != "":
		reply(200, object{"batch": object{"status": g.status, "spans_received": 4, "trace_ids": g.traceIDs}, "since": object{"turns": 2}})
	case r.URL.Query().Get("since") != "":
		g.asked++
		first := g.first
		if g.asked <= g.firstAfter {
			first = nil
		}
		reply(200, object{"first_trace_received_at": first, "since": g.since})
	default:
		reply(200, object{"project_key": "shop"})
	}
}

func newGateway(t *testing.T) *fakeGateway {
	return &fakeGateway{t: t, status: "done", traceIDs: []string{"t1"}}
}

func TestDoctorPasses(t *testing.T) {
	g := newGateway(t)
	g.sends = []int{503, 429}
	ta := newTestApp(t, g.ServeHTTP)
	ta.env["ZOROVAL_SETUP"], ta.env["ZOROVAL_SERVICE_NAME"] = testCode, "shop-api"
	dir := t.TempDir()
	write(t, dir, ".env", keyVar+"=\""+testKey+"\"\n")
	write(t, dir, "go.mod", "module x\n\nrequire github.com/openai/openai-go/v3 v3.8.1\n")
	out := ta.cli(0, "doctor", "--root", dir)
	contains(t, out, "[ok  ] package github.com/openai/openai-go/v3: v3.8.1", "[ok  ] key: found in .env, key id "+testID, "[warn] key loading",
		"[ok  ] gateway", "[ok  ] test trace: sent 2 test turns", "[ok  ] test trace processed: batch done, 4 spans", "[ok  ] grouping",
		"[warn] first trace received: no app traces yet", "Doctor: all required checks passed.")
	if strings.Join(g.events, " ") != "started doctor_started" {
		t.Errorf("progress: %v", g.events)
	}
	if len(g.batches) != 3 || g.batches[0] != g.batches[2] || g.batches[0][14] != '7' {
		t.Errorf("batches: %v", g.batches)
	}

	flat := func(list any) map[string]any {
		m := map[string]any{}
		for _, a := range list.([]any) {
			for _, v := range a.(object)["value"].(object) {
				m[a.(object)["key"].(string)] = v
			}
		}
		return m
	}
	resource := g.trace["resourceSpans"].([]any)[0].(object)
	about := flat(resource["resource"].(object)["attributes"])
	if about["service.name"] != "shop-api" || about["zoroval.sdk.name"] != "zoroval-go" {
		t.Errorf("resource: %v", about)
	}
	conversations, traces, turns := map[any]bool{}, map[any]bool{}, map[any]any{}
	steps := 0
	spans := resource["scopeSpans"].([]any)[0].(object)["spans"].([]any)
	for _, s := range spans {
		s := s.(object)
		attrs := flat(s["attributes"])
		conversations[attrs["zoroval.conversation.id"]] = true
		traces[s["traceId"]] = true
		if attrs["zoroval.test"] != true || len(s["traceId"].(string)) != 32 || len(s["spanId"].(string)) != 16 {
			t.Errorf("span: %v", s)
		}
		if attrs["zoroval.observation.type"] == "turn" {
			turns[s["spanId"]] = s["traceId"]
		}
	}
	for _, s := range spans {
		if s := s.(object); s["parentSpanId"] != nil && turns[s["parentSpanId"]] == s["traceId"] {
			steps++
		}
	}
	if len(spans) != 4 || len(conversations) != 1 || len(traces) != 2 || len(turns) != 2 || steps != 2 {
		t.Errorf("trace: %v", g.trace)
	}
}

func TestDoctorFailures(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*fakeGateway, *testApp)
		args   []string
		want   string
	}{
		"no key":        {func(_ *fakeGateway, ta *testApp) { delete(ta.env, keyVar) }, nil, "[FAIL] key: " + keyVar + " not found"},
		"not a key":     {func(_ *fakeGateway, ta *testApp) { ta.env[keyVar] = "hidden-value" }, nil, "is not a Zoroval ingest key"},
		"plain url":     {nil, []string{"--ingest-url", "http://example.com"}, "must be https"},
		"refused":       {func(g *fakeGateway, _ *testApp) { g.refuse = 401 }, nil, "refused the key (401 key_revoked)"},
		"gateway down":  {func(g *fakeGateway, _ *testApp) { g.refuse = 502 }, nil, "answered 502"},
		"not accepted":  {func(g *fakeGateway, _ *testApp) { g.sends = []int{400} }, nil, "[FAIL] test trace: not accepted (400"},
		"always busy":   {func(g *fakeGateway, _ *testApp) { g.sends = make([]int, 99); fill(g.sends, 503) }, nil, "not accepted (503"},
		"not processed": {func(g *fakeGateway, _ *testApp) { g.status = "queued" }, []string{"--timeout", "5"}, "batch status queued after 5s"},
		"not grouped":   {func(g *fakeGateway, _ *testApp) { g.traceIDs = []string{"t1", "t2"} }, nil, "[FAIL] grouping: expected 1 trace"},
		"no traffic":    {nil, []string{"--wait", "5"}, "[FAIL] first trace received"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateway(t)
			ta := newTestApp(t, g.ServeHTTP)
			ta.env[keyVar] = testKey
			if c.change != nil {
				c.change(g, ta)
			}
			out := ta.cli(1, append([]string{"doctor", "--root", t.TempDir()}, c.args...)...)
			contains(t, out, c.want, "Doctor: failed.")
		})
	}
}

func fill(list []int, value int) {
	for i := range list {
		list[i] = value
	}
}

func TestDoctorAppTraffic(t *testing.T) {
	g := newGateway(t)
	g.first, g.firstAfter = "2026-01-02T03:04:05Z", 3
	g.since = object{"ungrouped_turns": 4, "dropped_spans_reported": 2, "errors": []object{{"reason_code": "too_large", "count": 1}}}
	ta := newTestApp(t, g.ServeHTTP)
	ta.env[keyVar] = testKey
	out := ta.cli(0, "doctor", "--root", t.TempDir(), "--no-test-trace", "--wait", "60", "--json")
	var result struct {
		OK     bool
		Checks []check
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || !result.OK || len(g.batches) != 0 {
		t.Fatal(err, out)
	}
	contains(t, fmt.Sprint(result.Checks), "first at 2026-01-02", "4 turns", "2 dropped spans", "too_large: 1")
}
