package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testID   = "abcdefghij23"
	testKey  = "zv_ingest_" + testID + "_SecretSecretSecretSecret1234"
	testCode = "zvs_otter_SecretCodeSecretCode1234"
)

// testApp has its own environment and clock, and cannot reach any server but the given fake.
type testApp struct {
	*app
	t      *testing.T
	output bytes.Buffer
	env    map[string]string
	slept  []time.Duration
	opened []string
}

type onlyLocal struct{ t *testing.T }

func (o onlyLocal) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Hostname() != "127.0.0.1" {
		o.t.Errorf("request to %s", r.URL.Host)
		return nil, io.ErrUnexpectedEOF
	}
	return http.DefaultTransport.RoundTrip(r)
}

func newTestApp(t *testing.T, server http.HandlerFunc) *testApp {
	fake := httptest.NewServer(server)
	t.Cleanup(fake.Close)
	ta := &testApp{t: t, env: map[string]string{"ZOROVAL_APP_URL": fake.URL, "ZOROVAL_INGEST_URL": fake.URL}}
	clock := time.Now()
	hc := newHTTPClient()
	hc.Transport = onlyLocal{t}
	ta.app = &app{
		out: &ta.output, errOut: &ta.output, getenv: func(n string) string { return ta.env[n] }, http: hc,
		environ: func() (list []string) {
			for k, v := range ta.env {
				list = append(list, k+"="+v)
			}
			return list
		},
		now:         func() time.Time { return clock },
		sleep:       func(d time.Duration) { clock = clock.Add(d); ta.slept = append(ta.slept, d) },
		openBrowser: func(link string) { ta.opened = append(ta.opened, link) },
	}
	return ta
}

// cli runs a command and checks that no secret is in its output.
func (ta *testApp) cli(wantCode int, args ...string) string {
	ta.t.Helper()
	ta.output.Reset()
	ta.started = false
	code := ta.run(args)
	out := ta.output.String()
	if code != wantCode {
		ta.t.Fatalf("%v: exit code %d, want %d\n%s", args, code, wantCode, out)
	}
	for _, secret := range []string{testKey, "SecretSecret", testCode, "SecretCode", "hidden-value", "device-secret"} {
		if strings.Contains(out, secret) {
			ta.t.Fatalf("%v printed a secret:\n%s", args, out)
		}
	}
	return out
}

func contains(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// project makes a git repository that ignores .env.
func project(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "shop")
	write(t, dir, ".gitignore", ".env\n")
	gitIn(t, dir, "init", "-q")
	return dir
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func write(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestArguments(t *testing.T) {
	ta := newTestApp(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("request to %s", r.URL) })
	contains(t, ta.cli(0, "--version"), "zoroval dev\n")
	contains(t, ta.cli(0, "--help"), "detect", "login", "logout", "doctor")
	contains(t, ta.cli(0, "login", "--help"), "--replace", "--env-file, --file ENV_FILE")
	contains(t, ta.cli(2), "required: command")
	contains(t, ta.cli(2, "deploy"), "invalid command: 'deploy'")
	contains(t, ta.cli(2, "login", "--nope"), "unrecognized arguments: --nope")
	contains(t, ta.cli(2, "login", "--file"), "expected one argument")
	contains(t, ta.cli(2, "doctor", "--no-test-trace=1"), "takes no value")
	contains(t, ta.cli(2, "doctor", "--timeout", "soon"), "invalid number of seconds")
	contains(t, ta.cli(2, "detect", filepath.Join(t.TempDir(), "none")), "is not a folder")

	for _, args := range [][]string{{"login", "--file", "x"}, {"login", "--env-file=x"}, {"login", "--env", "x"}} {
		if _, v, err := parseArgs(args, commands, ""); err != nil || v["--env-file"] != "x" {
			t.Errorf("%v: %v %v", args, v, err)
		}
	}
	if _, v, err := parseArgs([]string{"detect", "app", "--json"}, commands, ""); err != nil || v["path"] != "app" || v["--json"] == "" {
		t.Error(v, err)
	}
}

func TestKeyAndURLRules(t *testing.T) {
	if keyID(testKey) != testID || keyID("sk-123") != "" {
		t.Error("wrong key id")
	}
	for raw, want := range map[string]bool{
		"https://ingest.zoroval.com": true, "http://localhost:4318": true, "http://127.0.0.1:1": true,
		"http://example.com": false, "https://a\nB=1": false, "": false,
	} {
		if ingestURLOK(raw) != want {
			t.Errorf("%q: want %v", raw, want)
		}
	}
}
