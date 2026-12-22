package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeApp plays the Zoroval app. Each poll takes the next reply; the last one repeats.
type fakeApp struct {
	mu       sync.Mutex
	start    object
	startAs  int
	polls    []object // "status" is the HTTP status
	requests []string
	bodies   []object
	progress int // status for progress events
}

func (f *fakeApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body object
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.requests = append(f.requests, r.URL.Path)
	f.bodies = append(f.bodies, body)
	reply := func(status int, o object) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(o)
	}
	switch r.URL.Path {
	case "/api/agent-setup/progress":
		reply(f.progress, object{"status": "ok"})
	case "/api/agent-connect":
		reply(f.startAs, f.start)
	case "/api/agent-connect/token":
		if body["device_code"] != "device-secret" {
			reply(400, nil)
			return
		}
		next := f.polls[0]
		if len(f.polls) > 1 {
			f.polls = f.polls[1:]
		}
		reply(next["http"].(int), next)
	default:
		reply(404, nil)
	}
}

func newFakeApp(polls ...object) *fakeApp {
	return &fakeApp{progress: 202, startAs: 200, polls: polls, start: object{
		"device_code": "device-secret", "user_code": "WXYZ-1234", "interval": 3, "expires_in": 600,
		"verification_uri_complete": "https://app.zoroval.com/connect?code=WXYZ-1234",
	}}
}

func granted() object {
	return object{"http": 200, "key": testKey, "key_id": testID, "project_key": "shop", "ingest_url": defaultIngestURL}
}

func TestLoginInBrowser(t *testing.T) {
	fake := newFakeApp(object{"http": 202}, object{"http": 429}, object{"http": 503}, granted())
	ta := newTestApp(t, fake.ServeHTTP)
	ta.terminal = true
	dir := project(t)
	path := write(t, dir, ".env", "OPENAI_API_KEY=hidden-value")
	out := ta.cli(0, "login", "--root", dir)
	contains(t, out, `approve the request named "shop (agent)"`, "code=WXYZ-1234", "Key written to .env", "key id "+testID+", project shop")
	if got := read(t, path); got != "OPENAI_API_KEY=hidden-value\n"+marker+"\n"+keyVar+"="+testKey+"\n" {
		t.Errorf("env file: %q", got)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if len(ta.slept) != 4 || ta.slept[0].Seconds() != 3 || ta.slept[2].Seconds() != 8 {
		t.Errorf("waits %v", ta.slept)
	}
	if len(ta.opened) != 1 {
		t.Errorf("opened %v", ta.opened)
	}
	if _, sent := fake.bodies[0]["setup_code"]; sent || len(fake.requests) != 5 {
		t.Errorf("requests %v", fake.requests)
	}

	contains(t, ta.cli(0, "login", "--root", dir), "already in .env. Nothing to do")
	if len(fake.requests) != 5 {
		t.Error("asked for approval with a key in place")
	}

	contains(t, ta.cli(0, "logout", "--root", dir), "Removed "+keyVar+" from .env. If key "+testID)
	if got := read(t, path); got != "OPENAI_API_KEY=hidden-value\n" {
		t.Errorf("after logout: %q", got)
	}
	contains(t, ta.cli(0, "logout", "--root", dir), "No lines written")
}

func TestLoginWithSetupCode(t *testing.T) {
	for _, progress := range []int{202, 404, 500} { // progress errors change nothing
		key := granted()
		key["ingest_url"] = "https://ingest.example.com"
		fake := newFakeApp(key)
		fake.progress = progress
		fake.start["approved"], fake.start["handle"], fake.start["project_name"] = true, "#ZVotter", "Shop"
		ta := newTestApp(t, fake.ServeHTTP)
		ta.env["ZOROVAL_SETUP"] = testCode
		dir := project(t)
		out := ta.cli(0, "login", "--root", dir, "--file", ".env")
		contains(t, out, "#ZVotter connected to Shop", urlVar+" was written too")
		if strings.Contains(out, "Open this link") || len(ta.slept) != 0 {
			t.Errorf("waited for a person: %v\n%s", ta.slept, out)
		}
		if got := strings.Join(fake.requests, " "); got != "/api/agent-setup/progress /api/agent-connect /api/agent-connect/token" {
			t.Errorf("requests: %s", got)
		}
		if fake.bodies[0]["event"] != "started" || fake.bodies[0]["code"] != testCode || fake.bodies[1]["setup_code"] != testCode {
			t.Errorf("bodies: %v", fake.bodies)
		}
		contains(t, ta.cli(0, "logout", "--root", dir), "Removed "+keyVar+", "+urlVar)
		if _, err := os.Stat(filepath.Join(dir, ".env")); !os.IsNotExist(err) {
			t.Error("logout left an empty file")
		}
	}
}

func TestLoginRefusals(t *testing.T) {
	wrongKey, plainURL := granted(), granted()
	wrongKey["key"] = "hidden-value"
	plainURL["ingest_url"] = "http://ingest.example.com"
	for name, c := range map[string]struct {
		poll object
		want string
	}{
		"denied":    {object{"http": 410, "status": "denied"}, "denied in the app"},
		"used":      {object{"http": 410, "status": "used"}, "already used"},
		"expired":   {object{"http": 410}, "The request expired. Run"},
		"timeout":   {object{"http": 202}, "expired before it was approved"},
		"wrong key": {wrongKey, "unknown format"},
		"plain url": {plainURL, "does not use https"},
	} {
		t.Run(name, func(t *testing.T) {
			ta := newTestApp(t, newFakeApp(c.poll).ServeHTTP)
			dir := project(t)
			contains(t, ta.cli(1, "login", "--root", dir), c.want)
			if _, err := os.Stat(filepath.Join(dir, ".env")); err == nil {
				t.Error("a file was written")
			}
		})
	}

	fake := newFakeApp()
	fake.startAs, fake.start = 410, object{"error": "setup_code_expired", "message": "This code expired: " + testCode}
	ta := newTestApp(t, fake.ServeHTTP)
	ta.env["ZOROVAL_SETUP"] = testCode
	contains(t, ta.cli(1, "login", "--root", project(t)), "This code expired: [setup code]")

	fake.startAs = 503
	delete(ta.env, "ZOROVAL_SETUP")
	contains(t, ta.cli(1, "login", "--root", project(t)), "Could not start sign-in", "status 503")
}

func TestRedirectIsNotFollowed(t *testing.T) {
	ta := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			t.Error("followed a redirect")
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	contains(t, ta.cli(1, "login", "--root", project(t)), "status 307")
}

func TestUnsafeEnvFile(t *testing.T) {
	ta := newTestApp(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("request to %s", r.URL) })
	refused := func(dir, want string, more ...string) {
		t.Helper()
		contains(t, ta.cli(1, append([]string{"login", "--root", dir}, more...)...), want)
	}
	dir := project(t)
	refused(dir, "not git-ignored; add it to .gitignore first", "--file", "keys.txt")
	refused(dir, "outside the project folder", "--file", "../.env")
	refused(dir, "does not exist", "--file", "none/.env")
	refused(t.TempDir(), "not inside a git repository")

	write(t, dir, ".env", "A=1\n")
	gitIn(t, dir, "add", "-f", ".env")
	refused(dir, "tracked by git")

	linked := project(t)
	if err := os.Symlink(write(t, linked, "real", ""), filepath.Join(linked, ".env")); err == nil {
		refused(linked, "is a symlink")
	}

	other := project(t)
	write(t, other, ".env", urlVar+"=http://localhost:1\n")
	refused(other, "already sets "+urlVar)

	ta.env[keyVar] = testKey
	contains(t, ta.cli(0, "login", "--root", dir), "already set in the environment")
}

func TestReplace(t *testing.T) {
	ta := newTestApp(t, newFakeApp(granted()).ServeHTTP)
	dir := project(t)
	path := write(t, dir, ".env", "A=1\r\nexport "+keyVar+"=hidden-value\nB=2\n")
	contains(t, ta.cli(0, "login", "--root", dir), "Nothing to do")
	ta.cli(0, "login", "--root", dir, "--replace")
	if got := read(t, path); got != "A=1\r\nB=2\n"+marker+"\n"+keyVar+"="+testKey+"\n" {
		t.Errorf("env file: %q", got)
	}
}

func TestLogoutKeepsOtherLines(t *testing.T) {
	ta := newTestApp(t, func(http.ResponseWriter, *http.Request) {})
	dir := t.TempDir()
	path := write(t, dir, ".env", urlVar+"=http://localhost:1\nA=1\n"+marker+"\n"+keyVar+"="+testKey+"\n\n# note\nB=2")
	contains(t, ta.cli(0, "logout", "--root", dir), "Removed "+keyVar+" from .env", "still sets "+urlVar)
	if got := read(t, path); got != urlVar+"=http://localhost:1\nA=1\n\n# note\nB=2" {
		t.Errorf("env file: %q", got)
	}
	own := write(t, dir, "own.env", keyVar+"="+testKey+"\n")
	contains(t, ta.cli(0, "logout", "--root", dir, "--file", "own.env"), "No lines written", "still sets "+keyVar)
	if read(t, own) != keyVar+"="+testKey+"\n" {
		t.Error("removed a line login did not write")
	}
}
