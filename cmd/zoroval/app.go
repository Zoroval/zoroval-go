package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

const sdkName = "zoroval-go"

// app is everything a command needs from outside, so that tests can replace it.
type app struct {
	out, errOut io.Writer
	getenv      func(string) string
	environ     func() []string
	http        *http.Client
	now         func() time.Time
	sleep       func(time.Duration)
	openBrowser func(string)
	terminal    bool // a person is looking at the output
	started     bool // the setup progress has its first event
}

func newApp() *app {
	terminal := false
	if info, err := os.Stdout.Stat(); err == nil {
		terminal = info.Mode()&os.ModeCharDevice != 0
	}
	return &app{
		out: os.Stdout, errOut: os.Stderr, getenv: os.Getenv, environ: os.Environ,
		http: newHTTPClient(), now: time.Now, sleep: time.Sleep, openBrowser: openBrowser, terminal: terminal,
	}
}

// newHTTPClient never follows a redirect: the requests carry a setup code or the ingest key.
func newHTTPClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (a *app) say(format string, args ...any) { fmt.Fprintf(a.out, format+"\n", args...) }

func (a *app) appURL() string { return orDefault(a.getenv("ZOROVAL_APP_URL"), defaultAppURL) }

func (a *app) printJSON(v any) {
	enc := json.NewEncoder(a.out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

var releaseVersion = regexp.MustCompile(`^v(\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?)$`)

// version is the released version that `go run ...@latest` built, or "dev" for a local checkout.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if m := releaseVersion.FindStringSubmatch(info.Main.Version); m != nil && !strings.HasPrefix(m[1], "0.0.0-") {
			return m[1]
		}
	}
	return "dev"
}

func openBrowser(link string) {
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return
	}
	name, args := "xdg-open", []string{link}
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", link}
	}
	_ = exec.Command(name, args...).Start() // the link is printed too
}

var keyPattern = regexp.MustCompile(`^zv_ingest_([a-z2-7]{12})_[0-9A-Za-z]{20,64}$`)

// keyID is the public part of an ingest key, or "" when the text is not a key.
func keyID(key string) string {
	if m := keyPattern.FindStringSubmatch(strings.TrimSpace(key)); m != nil {
		return m[1]
	}
	return ""
}

// ingestURLOK allows https, and plain http only to this machine: the key is in every request.
func ingestURLOK(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	host := u.Hostname()
	return u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1")
}

type object = map[string]any

// call sends one request and returns the status and the JSON object of the reply. The status is 0 when
// there was no usable reply. Errors are described without the request, which can hold a secret.
func (a *app) call(method, target string, header http.Header, body []byte, timeout time.Duration) (int, object, http.Header) {
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return 0, object{"message": "the address is not valid"}, nil
	}
	req.Header = header
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", sdkName+"/"+version())
	client := *a.http
	client.Timeout = max(timeout, time.Millisecond)
	resp, err := client.Do(req)
	if err != nil {
		return 0, object{"message": "no connection"}, nil
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, object{"message": "the connection was cut"}, nil
	}
	reply := object{}
	if len(bytes.TrimSpace(text)) > 0 {
		if json.Unmarshal(text, &reply) != nil || reply == nil {
			reply = object{}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return 0, object{"message": "the reply was not JSON"}, nil
			}
		}
	}
	return resp.StatusCode, reply, resp.Header
}

func (a *app) post(target string, payload object, timeout time.Duration) (int, object) {
	body, _ := json.Marshal(payload) // strings and maps: cannot fail
	status, reply, _ := a.call(http.MethodPost, target, http.Header{"Content-Type": {"application/json"}}, body, timeout)
	return status, reply
}

func text(o object, key string) string {
	s, _ := o[key].(string)
	return s
}

func number(o object, key string) float64 {
	n, _ := o[key].(float64)
	return n
}

func child(o object, key string) object {
	c, _ := o[key].(object)
	return c
}

func show(s string) string { return orDefault(s, "unknown") }
