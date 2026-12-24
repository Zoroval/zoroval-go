// Package zoroval sends an LLM app's traces to Zoroval as whole conversations.
//
// A model call never waits for this package. Inside the call it only copies bytes as they pass and
// makes one hand-off that cannot block. Parsing, redaction, encoding and sending run in the
// background, and traces are dropped rather than slowing the app.
package zoroval

import (
	"context"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	sdkName           = "zoroval-go"
	version           = "0.2.0"
	defaultIngestURL  = "https://ingest.zoroval.com"
	defaultUserIDSalt = "zoroval:user_id:v1"
)

var keyPattern = regexp.MustCompile(`^zv_ingest_[a-z2-7]{12}_[0-9A-Za-z]{20,64}$`)

type config struct {
	apiKey, ingestURL             string
	service, environment, release string
	sampleRate                    float64
	enabled                       bool
	redactBasic                   bool
	redactFunc                    func(string) string
	hashUserID                    bool
	userIDSalt                    string
	captureUngrouped              bool
	runKind                       string

	maxCallBytes     int64 // captured bytes of one request or one reply
	maxCaptureBytes  int64 // captured bytes held by all calls, until the worker has read them
	maxQueueRecords  int
	maxPendingBytes  int // encoded spans waiting to be sent
	maxBatchBytes    int
	maxContentBytes  int // all content of one span; the gateway refuses spans over 4 MiB
	maxMetadataBytes int
	flushInterval    time.Duration
	requestTimeout   time.Duration
	maxBatchAge      time.Duration
}

// Option configures Init.
type Option func(*config)

// WithAPIKey sets the ingest key. The default is the ZOROVAL_INGEST_KEY environment variable.
func WithAPIKey(key string) Option { return func(c *config) { c.apiKey = key } }

// WithIngestURL sets where traces are sent.
func WithIngestURL(u string) Option { return func(c *config) { c.ingestURL = u } }

// WithServiceName names this service in Zoroval.
func WithServiceName(name string) Option { return func(c *config) { c.service = name } }

// WithEnvironment sets the environment, for example "production".
func WithEnvironment(name string) Option { return func(c *config) { c.environment = name } }

// WithRelease sets the version of your app.
func WithRelease(name string) Option { return func(c *config) { c.release = name } }

// WithSampleRate keeps this share of conversations, from 0 to 1. A conversation is kept whole.
func WithSampleRate(rate float64) Option { return func(c *config) { c.sampleRate = rate } }

// WithEnabled turns tracing on or off.
func WithEnabled(on bool) Option { return func(c *config) { c.enabled = on } }

// WithBasicRedaction replaces card numbers, emails, phone numbers, Aadhaar, PAN and API keys with
// labels before anything leaves the app.
func WithBasicRedaction() Option { return func(c *config) { c.redactBasic = true } }

// WithRedactFunc runs fn on every text in prompts, outputs, tool calls and metadata, after the basic
// redaction when both are on. If fn panics, that field is not sent. fn runs in the background, never
// inside a model call.
func WithRedactFunc(fn func(text string) string) Option {
	return func(c *config) { c.redactFunc = fn }
}

// WithHashUserID hashes user IDs locally with HMAC-SHA256 before they leave the app. Off by default.
func WithHashUserID() Option { return func(c *config) { c.hashUserID = true } }

// WithUserIDSalt sets the salt used when WithHashUserID is enabled. It is independent of the ingest key.
func WithUserIDSalt(salt string) Option { return func(c *config) { c.userIDSalt = salt } }

// WithCaptureUngrouped controls whether model calls without a conversation, parent span, or OpenAI
// Responses grouping field are recorded. Default is true.
func WithCaptureUngrouped(on bool) Option { return func(c *config) { c.captureUngrouped = on } }

// WithRunKind sets the default zoroval.run.kind attribute for spans emitted by this process.
// Accepted values are "automated", "scheduled", and "test" (normalized case-insensitively to
// "automated"). Unknown or empty values are ignored. It never sets zoroval.test.
func WithRunKind(kind string) Option { return func(c *config) { c.runKind = normalizeRunKind(kind) } }

func resolve(opts []Option) *config {
	c := &config{
		apiKey:           os.Getenv("ZOROVAL_INGEST_KEY"),
		ingestURL:        envOr("ZOROVAL_INGEST_URL", defaultIngestURL),
		service:          envOr("ZOROVAL_SERVICE_NAME", os.Getenv("OTEL_SERVICE_NAME")),
		environment:      os.Getenv("ZOROVAL_ENVIRONMENT"),
		release:          os.Getenv("ZOROVAL_RELEASE"),
		userIDSalt:       os.Getenv("ZOROVAL_USER_ID_SALT"),
		sampleRate:       1,
		enabled:          true,
		captureUngrouped: true,

		maxCallBytes:     16 << 20,
		maxCaptureBytes:  64 << 20,
		maxQueueRecords:  4096,
		maxPendingBytes:  64 << 20,
		maxBatchBytes:    4 << 20,
		maxContentBytes:  3 << 20,
		maxMetadataBytes: 16 << 10,
		flushInterval:    time.Second,
		requestTimeout:   30 * time.Second,
		maxBatchAge:      time.Hour,
	}
	if rate, err := strconv.ParseFloat(os.Getenv("ZOROVAL_SAMPLE_RATE"), 64); err == nil {
		c.sampleRate = rate
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ZOROVAL_ENABLED"))) {
	case "0", "false", "no", "off":
		c.enabled = false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ZOROVAL_HASH_USER_ID"))) {
	case "1", "true", "yes", "on":
		c.hashUserID = true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ZOROVAL_CAPTURE_UNGROUPED"))) {
	case "0", "false", "no", "off":
		c.captureUngrouped = false
	}
	for _, opt := range opts {
		opt(c)
	}
	c.apiKey = strings.TrimSpace(c.apiKey)
	if c.service == "" {
		c.service = strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	}
	return c
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// ingestURLOK allows https, and plain http only to this machine: the key is in every request.
func ingestURLOK(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1")
}

var (
	active     atomic.Pointer[client]
	lastClient atomic.Pointer[client]
	final      atomic.Pointer[Stats] // what the last client had done when it stopped
	initMu     sync.Mutex
)

// Init starts tracing. Without a key it does nothing and the app runs as before. Calling it again
// while tracing is on does nothing.
func Init(opts ...Option) {
	initMu.Lock()
	defer initMu.Unlock()
	if active.Load() != nil {
		return
	}
	cfg := resolve(opts)
	switch {
	case !cfg.enabled || cfg.apiKey == "":
		return
	case !keyPattern.MatchString(cfg.apiKey):
		log.Print("zoroval: the ingest key is not a Zoroval ingest key. Tracing is off.")
		return
	case !ingestURLOK(cfg.ingestURL):
		log.Print("zoroval: the ingest URL must use https. Tracing is off.")
		return
	}
	c := newClient(cfg)
	lastClient.Store(c)
	c.start()
	active.Store(c)
}

// Flush waits until everything captured so far has been sent, or ctx ends.
func Flush(ctx context.Context) error {
	if c := active.Load(); c != nil {
		return c.flush(ctx)
	}
	return nil
}

// Shutdown sends what is waiting and stops tracing. If ctx has no deadline, it waits at most 5
// seconds. Call it when the server stops, after the last request.
func Shutdown(ctx context.Context) error {
	initMu.Lock()
	defer initMu.Unlock()
	c := active.Swap(nil)
	if c == nil {
		return nil
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	c.unpaced.Store(true) // the app is stopping: finish quickly
	err := c.flush(ctx)
	c.stop()
	s := c.stats()
	final.Store(&s)
	return err
}

// Stats reports what tracing has done in this process.
type Stats struct {
	Enabled          bool
	Sent             int64  // spans the gateway accepted
	Dropped          int64  // spans lost to full queues, refusals or age
	Waiting          int64  // spans captured and not yet sent
	Trimmed          int64  // calls recorded without their full content: too large, or too much at once
	SkippedUngrouped int64  // model calls skipped because captureUngrouped is false and they had no grouping context
	LastError        string // why the last send failed; empty after a success
}

// Status returns the current Stats. After Shutdown it returns the final ones.
func Status() Stats {
	if c := active.Load(); c != nil {
		s := c.stats()
		s.Enabled = true
		return s
	}
	if s := final.Load(); s != nil {
		return *s
	}
	return Stats{}
}

func (c *client) stats() Stats {
	s := Stats{
		Sent:             c.sent.Load(),
		Dropped:          c.dropped.Load(),
		Waiting:          c.waiting.Load(),
		Trimmed:          c.trimmed.Load(),
		SkippedUngrouped: c.skippedUngrouped.Load(),
	}
	if e := c.lastError.Load(); e != nil {
		s.LastError = *e
	}
	return s
}
