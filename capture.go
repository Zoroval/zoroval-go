package zoroval

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Everything in this file runs inside the app's model call. Allowed: reading the context, the clock,
// copying bytes, and client.submit, which cannot block. Not allowed: parsing, encoding, logging,
// network, disk, or reading anything the app has not asked for.

// api is the wire format of a call.
type api uint8

const (
	apiNone api = iota
	apiOpenAIChat
	apiOpenAIResponses
	apiAnthropic
	apiGemini
)

func routeOf(req *http.Request) api {
	if req.Method != http.MethodPost || req.URL == nil || req.Body == nil {
		return apiNone
	}
	path := strings.TrimSuffix(req.URL.Path, "/")
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		return apiOpenAIChat
	case strings.HasSuffix(path, "/responses"):
		return apiOpenAIResponses
	case strings.HasSuffix(path, "/messages"):
		return apiAnthropic
	case strings.HasSuffix(path, ":generateContent"), strings.HasSuffix(path, ":streamGenerateContent"):
		return apiGemini
	}
	return apiNone
}

// Middleware traces the calls of a client that takes middleware, such as the official OpenAI and
// Anthropic clients:
//
//	client := openai.NewClient(option.WithMiddleware(zoroval.Middleware()))
func Middleware() func(*http.Request, func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	return capture
}

// Transport traces the calls of any client that takes an *http.Client:
//
//	httpClient := &http.Client{Transport: zoroval.Transport(nil)}
//
// base does the real work; nil means http.DefaultTransport. Requests that are not model calls pass
// through untouched.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{base}
}

type transport struct{ base http.RoundTripper }

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	return capture(req, t.base.RoundTrip)
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach the real transport.
func (t *transport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

type captureKey struct{}

// call is one HTTP call to a model provider. After submit it belongs to the worker.
type call struct {
	client  *client
	api     api
	host    string
	port    string
	path    string
	parent  spanContext
	attempt string   // the client library's own retry count; empty when it does not say
	key     retryKey // worker only

	mu   sync.Mutex // the transport can still be sending while the app closes the reply
	done bool
	req  buffer
	resp buffer

	start, first, end time.Time
	own               time.Duration // time this package took inside the call
	status            int
	contentType       string
	encoding          string
	err               string // the call or the reply failed; empty when it did not
	errType           string
}

func capture(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	c := active.Load()
	if c == nil || spanFrom(req.Context()).skip {
		return next(req)
	}
	begun := time.Now()
	route := routeOf(req)
	if route == apiNone || req.Context().Value(captureKey{}) != nil { // already captured by an outer layer
		return next(req)
	}
	k := &call{client: c, api: route, host: req.URL.Hostname(), port: req.URL.Port(), path: req.URL.Path,
		parent: spanFrom(req.Context()), attempt: req.Header.Get("X-Stainless-Retry-Count")}
	k.req = buffer{budget: &c.budget, max: c.cfg.maxCallBytes}
	k.resp = k.req

	// A RoundTripper must not change the request it was given, so the copy goes on a shallow clone.
	traced := req.WithContext(context.WithValue(req.Context(), captureKey{}, true))
	traced.Body = &requestTee{ReadCloser: req.Body, call: k}
	if get := req.GetBody; get != nil {
		traced.GetBody = func() (io.ReadCloser, error) { // sent again on a new connection: start over
			body, err := get()
			if err != nil {
				return nil, err
			}
			k.restart()
			return &requestTee{ReadCloser: body, call: k}, nil
		}
	}
	k.start = time.Now()
	k.own = k.start.Sub(begun)
	wrapped := false
	defer func() {
		if !wrapped {
			k.finish(nil)
		}
	}()
	resp, err := next(traced)
	if err != nil || resp == nil || resp.Body == nil || resp.StatusCode == http.StatusSwitchingProtocols {
		if resp != nil {
			k.status = resp.StatusCode
		}
		wrapped = true
		k.finish(err)
		return resp, err
	}
	k.status = resp.StatusCode
	k.contentType = resp.Header.Get("Content-Type")
	k.encoding = resp.Header.Get("Content-Encoding")
	tee := &responseTee{ReadCloser: resp.Body, call: k}
	runtime.SetFinalizer(tee, func(t *responseTee) { t.call.finish(nil) })
	resp.Body = tee
	wrapped = true
	return resp, nil
}

func (k *call) restart() {
	k.mu.Lock()
	if !k.done {
		k.req.release()
		k.req.over = false
	}
	k.mu.Unlock()
}

// finish hands the call to the worker, once.
func (k *call) finish(err error) {
	k.mu.Lock()
	if k.done {
		k.mu.Unlock()
		return
	}
	k.done = true
	k.end = time.Now()
	if err != nil && err != io.EOF && !errors.Is(err, context.Canceled) {
		k.err = err.Error()
		k.errType = "APIConnectionError"
		if errors.Is(err, context.DeadlineExceeded) {
			k.errType = "APITimeoutError"
		}
	}
	k.mu.Unlock()
	k.client.submit(record{call: k})
}

type requestTee struct {
	io.ReadCloser
	call *call
}

func (t *requestTee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		k := t.call
		begun := time.Now()
		k.mu.Lock()
		if !k.done {
			k.req.write(p[:n])
			k.own += time.Since(begun)
		}
		k.mu.Unlock()
	}
	return n, err
}

type responseTee struct {
	io.ReadCloser
	call *call
}

func (t *responseTee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	k := t.call
	if n > 0 {
		begun := time.Now()
		k.mu.Lock()
		if !k.done {
			if k.first.IsZero() {
				k.first = begun
			}
			k.resp.write(p[:n])
			k.own += time.Since(begun)
		}
		k.mu.Unlock()
	}
	if err != nil {
		runtime.SetFinalizer(t, nil)
		k.finish(err)
	}
	return n, err
}

func (t *responseTee) Close() error {
	runtime.SetFinalizer(t, nil)
	defer t.call.finish(nil)
	return t.ReadCloser.Close()
}
