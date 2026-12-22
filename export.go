package zoroval

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// outbox holds encoded spans between the worker and the sender. The app never touches it.
type outbox struct {
	mu    sync.Mutex
	spans [][]byte
	size  int
	max   int
	batch int
	ready chan struct{}
	flush chan struct{} // wakes backoff sleep when Flush or Shutdown waits
	hurry atomic.Int32  // flushes waiting: send at once
	spare chan []byte   // buffers of sent spans, to use again
}

func (o *outbox) init(cfg *config) {
	o.max, o.batch, o.ready = cfg.maxPendingBytes, cfg.maxBatchBytes, make(chan struct{}, 1)
	o.flush = make(chan struct{}, 1)
	o.spare = make(chan []byte, 8)
}

// buffer returns an empty buffer that holds at least size bytes. Large ones are reused.
func (o *outbox) buffer(size int) []byte {
	if size >= 64<<10 {
		select {
		case b := <-o.spare:
			if cap(b) >= size {
				return b[:0]
			}
		default:
		}
		size += size / 4 // so that the next span of about this size fits too
	}
	return make([]byte, 0, size)
}

func (o *outbox) reuse(spans [][]byte) {
	for _, b := range spans {
		if cap(b) >= 64<<10 {
			select {
			case o.spare <- b:
			default:
			}
		}
	}
}

func (o *outbox) wake() {
	select {
	case o.ready <- struct{}{}:
	default:
	}
}

func (o *outbox) wakeFlush() {
	select {
	case o.flush <- struct{}{}:
	default:
	}
}

func (o *outbox) drainFlush() {
	select {
	case <-o.flush:
	default:
	}
}

// add queues a span and returns how many old ones were dropped to make room.
func (o *outbox) add(span []byte) (dropped int) {
	o.mu.Lock()
	o.spans = append(o.spans, span)
	o.size += len(span)
	for o.size > o.max && len(o.spans) > 1 {
		o.size -= len(o.spans[0])
		o.spans[0] = nil
		o.spans = o.spans[1:]
		dropped++
	}
	full := o.size >= o.batch
	o.mu.Unlock()
	if full || o.hurry.Load() > 0 {
		o.wake()
	}
	return dropped
}

func (o *outbox) take() [][]byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, size := 0, 0
	for n < len(o.spans) && n < 4096 && (n == 0 || size+len(o.spans[n]) <= o.batch) {
		size += len(o.spans[n])
		n++
	}
	spans := append([][]byte(nil), o.spans[:n]...)
	clear(o.spans[:n])
	o.spans = o.spans[n:]
	o.size -= size
	return spans
}

type batch struct {
	id    string // the gateway stores a resent batch once
	spans [][]byte
	born  time.Time
	body  []byte
}

func newBatch(spans [][]byte, born time.Time) *batch {
	var id [16]byte
	_, _ = rand.Read(id[:])
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	h := hex.EncodeToString(id[:])
	return &batch{id: h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], spans: spans, born: born}
}

func (c *client) send() {
	defer c.stopped.Done()
	transport := http.DefaultTransport
	if t, ok := transport.(*http.Transport); ok {
		transport = t.Clone() // our own connections: the app's pool is not shared
	}
	hc := &http.Client{
		Transport:     transport,
		Timeout:       c.cfg.requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, // the key stays with this host
	}
	defer hc.CloseIdleConnections()
	p := newPacer(c)
	var work []*batch
	failures := 0
	timer := time.NewTimer(c.cfg.flushInterval)
	defer timer.Stop()
	for {
		if len(work) == 0 {
			if spans := c.out.take(); len(spans) > 0 {
				work = append(work, newBatch(spans, time.Now()))
			}
		}
		if len(work) == 0 {
			resetTimer(timer, c.cfg.flushInterval)
			select {
			case <-c.quit:
				return
			case <-timer.C:
			case <-c.out.ready:
			}
			continue
		}
		b := work[0]
		c.out.drainFlush()
		p.begin()
		outcome := c.post(hc, b, p)
		switch {
		case outcome.ok:
			failures = 0
			work = work[1:]
			c.out.reuse(b.spans)
			c.waiting.Add(-int64(len(b.spans)))
			c.sent.Add(int64(len(b.spans)) - outcome.rejected)
			c.dropped.Add(outcome.rejected)
			c.reported.Add(outcome.rejected) // the gateway knows
			c.lastError.Store(nil)
			// Let spans gather for one interval, unless there is a full batch or someone waits.
			if len(work) == 0 && c.out.hurry.Load() == 0 {
				resetTimer(timer, c.cfg.flushInterval)
				select {
				case <-c.quit:
					return
				case <-timer.C:
				case <-c.out.ready:
				}
			}
			continue
		case outcome.split && len(b.spans) > 1:
			half := len(b.spans) / 2
			work = append([]*batch{newBatch(b.spans[:half], b.born), newBatch(b.spans[half:], b.born)}, work[1:]...)
			continue
		case !outcome.retry || time.Since(b.born) > c.cfg.maxBatchAge:
			work = work[1:]
			c.drop(int64(len(b.spans)))
			c.lastError.Store(&outcome.reason)
			c.logOnce("refused:"+outcome.reason, "zoroval: traces were not accepted ("+outcome.reason+").")
			if !outcome.off {
				continue
			}
			// The key was refused: stop capturing, drop pending work, and unblock flush callers.
			for _, rest := range work {
				c.drop(int64(len(rest.spans)))
			}
			work = nil
			c.disable()
			return
		}
		c.lastError.Store(&outcome.reason)
		wait := backoffDelay(failures)
		failures++
		resetTimer(timer, max(wait, outcome.after))
		select {
		case <-c.quit:
			return
		case <-c.sending.Done():
			return
		case <-c.out.flush:
		case <-timer.C:
		}
	}
}

// backoffDelay returns exponential backoff with equal jitter in [base/2, base].
func backoffDelay(failures int) time.Duration {
	base := min(500*time.Millisecond<<min(max(failures, 0), 7), time.Minute)
	half := base / 2
	if half <= 0 {
		return base
	}
	return half + mrand.N(half+1)
}

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

func (c *client) discard() {
	for spans := c.out.take(); len(spans) > 0; spans = c.out.take() {
		c.drop(int64(len(spans)))
	}
}

type outcome struct {
	ok, retry, split, off bool
	after                 time.Duration
	reason                string
	rejected              int64 // spans the gateway refused inside an accepted batch
}

func (c *client) post(hc *http.Client, b *batch, p *pacer) outcome {
	if b.body == nil {
		b.body = c.encodeBatch(b.spans, p)
	}
	req, err := http.NewRequestWithContext(c.sending, http.MethodPost, strings.TrimRight(c.cfg.ingestURL, "/")+"/v1/traces", bytes.NewReader(b.body))
	if err != nil {
		return outcome{reason: "bad ingest URL"}
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", sdkName+"/"+version)
	req.Header.Set("X-Zoroval-Batch-Id", b.id)
	dropped := c.dropped.Load()
	if n := dropped - c.reported.Load(); n > 0 {
		req.Header.Set("X-Zoroval-Dropped-Spans", strconv.FormatInt(n, 10))
	}
	resp, err := hc.Do(req)
	if err != nil {
		var timeout interface{ Timeout() bool }
		return outcome{retry: true, split: len(b.body) > 64<<10 && errors.As(err, &timeout) && timeout.Timeout(), reason: "connection failed"}
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.reported.Store(dropped)
		var reply struct {
			PartialSuccess struct {
				RejectedSpans json.Number `json:"rejectedSpans"`
			} `json:"partialSuccess"`
		}
		_ = json.Unmarshal(text, &reply)
		rejected, _ := reply.PartialSuccess.RejectedSpans.Int64()
		return outcome{ok: true, rejected: min(max(rejected, 0), int64(len(b.spans)))}
	}
	var status struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(text, &status)
	out := outcome{reason: strings.TrimSpace(strconv.Itoa(resp.StatusCode) + " " + status.Message)}
	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		out.off = true
	case code == http.StatusRequestEntityTooLarge:
		out.split = true
	case code == http.StatusRequestTimeout:
		out.split, out.retry = true, true
	case code == http.StatusTooManyRequests || code >= 500:
		out.retry = true
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
			out.after = min(time.Duration(seconds)*time.Second, time.Hour)
		}
	}
	return out
}

func (c *client) encodeBatch(spans [][]byte, p *pacer) []byte {
	resource := []attribute{{"service.name", c.cfg.service}, {"zoroval.sdk.name", sdkName}, {"zoroval.sdk.version", version}}
	if c.cfg.environment != "" {
		resource = append(resource, attribute{"deployment.environment.name", c.cfg.environment})
	}
	if c.cfg.release != "" {
		resource = append(resource, attribute{"service.version", c.cfg.release})
	}
	var out bytes.Buffer
	c.zip.Reset(&out)
	z := c.zip
	write := func(b []byte) {
		for len(b) > 0 {
			n := min(len(b), paceStride)
			_, _ = z.Write(b[:n]) // to memory: cannot fail
			b = b[n:]
			p.tick()
		}
	}
	head := appendAttributes([]byte(`{"resourceSpans":[{"resource":{"attributes":`), resource, nil)
	write(append(head, `},"scopeSpans":[{"scope":{"name":"zoroval","version":"`+version+`"},"spans":[`...))
	for i, s := range spans {
		if i > 0 {
			write([]byte{','})
		}
		write(s)
	}
	write([]byte(`]}]}]}`))
	_ = z.Close()
	return out.Bytes()
}
