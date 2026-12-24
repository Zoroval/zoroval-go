package zoroval

import (
	"compress/gzip"
	"context"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// record is one finished piece of work handed from the app to the worker.
type record struct {
	call *call
	obs  *Observation
}

type client struct {
	cfg      *config
	budget   budget
	records  chan record
	quit     chan struct{}
	quitOnce sync.Once
	disabled atomic.Bool
	sending  context.Context // ends with quit, so a send in progress stops too
	cancel   context.CancelFunc
	stopped  sync.WaitGroup
	unpaced  atomic.Bool

	out outbox
	zip *gzip.Writer // sender only

	waiting          atomic.Int64
	sent             atomic.Int64
	dropped          atomic.Int64
	trimmed          atomic.Int64
	skippedUngrouped atomic.Int64
	reported         atomic.Int64 // drops the gateway has been told about
	lastError        atomic.Pointer[string]
	logged           sync.Map

	poke    chan struct{}        // tells the worker that someone waits for everything
	retries retries              // worker only
	tools   toolLinks            // worker only
	chained map[traceID]struct{} // traces whose calls continue an earlier OpenAI response; worker only

	// Buffers reused from one record to the next. Worker only.
	scratch, text, attrs []byte
}

func newClient(cfg *config) *client {
	c := &client{cfg: cfg, records: make(chan record, cfg.maxQueueRecords), quit: make(chan struct{}), poke: make(chan struct{}, 1),
		chained: map[traceID]struct{}{}}
	c.budget.max = cfg.maxCaptureBytes
	c.sending, c.cancel = context.WithCancel(context.Background())
	c.out.init(cfg)
	c.zip, _ = gzip.NewWriterLevel(nil, gzip.BestSpeed)
	return c
}

func (c *client) start() {
	c.stopped.Add(2)
	go c.work()
	go c.send()
}

func (c *client) closeQuit() {
	c.quitOnce.Do(func() { close(c.quit) })
	c.cancel()
}

func (c *client) stop() {
	c.closeQuit()
	c.stopped.Wait()
}

// submit is the only way from the app to the worker. It never waits: a full queue drops the record.
func (c *client) submit(r record) {
	if c.disabled.Load() {
		r.release()
		c.dropped.Add(1)
		return
	}
	c.waiting.Add(1)
	select {
	case c.records <- r:
		if c.disabled.Load() {
			c.drainRecords()
		}
	default:
		r.release()
		c.drop(1)
	}
}

func (c *client) drainRecords() {
	for {
		select {
		case r := <-c.records:
			r.release()
			c.drop(1)
		default:
			return
		}
	}
}

func (c *client) drainDisabled() {
	c.drainRecords()
	if n := len(c.retries.failed); n > 0 {
		clear(c.retries.failed)
		c.retries.failed = c.retries.failed[:0]
		c.drop(int64(n))
	}
	if n := len(c.tools.held); n > 0 {
		clear(c.tools.held)
		c.tools.held = c.tools.held[:0]
		c.drop(int64(n))
	}
	c.discard()
	c.storeFinal()
}

func (c *client) storeFinal() {
	if lastClient.Load() == c {
		s := c.stats()
		final.Store(&s)
	}
}

func (c *client) disable() {
	c.disabled.Store(true)
	c.discard()
	c.drainRecords()
	c.storeFinal()
	active.CompareAndSwap(c, nil)
	c.closeQuit()
}

func (r record) release() {
	if r.call != nil {
		r.call.req.release()
		r.call.resp.release()
	}
}

func (c *client) drop(n int64) {
	c.waiting.Add(-n)
	c.dropped.Add(n)
}

func (c *client) work() {
	defer c.stopped.Done()
	p := newPacer(c)
	tick := time.NewTimer(time.Hour)
	defer tick.Stop()
	for {
		if c.retries.waiting()+c.tools.waiting() > 0 {
			resetTimer(tick, 250*time.Millisecond)
		} else {
			resetTimer(tick, time.Hour)
		}
		select {
		case <-c.quit:
			if c.disabled.Load() {
				c.drainDisabled()
			}
			return
		case r := <-c.records:
			c.process(r, p)
			continue
		case <-tick.C:
		case <-c.poke:
			// Records that were handed over before the flush come first.
			for more := true; more; {
				select {
				case r := <-c.records:
					c.process(r, p)
				default:
					more = false
				}
			}
		}
		p.begin()
		c.retries.release(c, c.out.hurry.Load() > 0)
		c.tools.release(c, c.out.hurry.Load() > 0, p)
	}
}

func (c *client) process(r record, p *pacer) {
	defer r.release()
	defer c.trimBuffers()
	if c.disabled.Load() {
		c.drop(1)
		return
	}
	defer func() {
		if e := recover(); e != nil { // a reply we cannot read must not stop the app or later traces
			c.logOnce("panic", "zoroval: one trace could not be read and was dropped.")
			c.drop(1)
		}
	}()
	p.begin()
	var s *span
	if r.call != nil {
		s = c.readCall(r.call, p)
	} else {
		if r.obs.kind == "tool" && r.obs.callID == "" && !c.tools.claim(r.obs, false) {
			c.tools.hold(r.obs) // the reply that asked for it may still be open
			return
		}
		s = c.readObservation(r.obs, p)
	}
	if s == nil || !keep(s, c.cfg.sampleRate) {
		c.waiting.Add(-1)
		return
	}
	encoded := s.encode(p)
	if r.call != nil && c.retries.hold(r.call, encoded) {
		return
	}
	c.queue(encoded)
}

func (c *client) queue(span []byte) {
	if c.disabled.Load() {
		c.drop(1)
		return
	}
	c.drop(int64(c.out.add(span)))
	if c.disabled.Load() {
		c.discard()
	}
}

// trimBuffers lets go of buffers that one rare large call made grow.
func (c *client) trimBuffers() {
	for _, b := range []*[]byte{&c.scratch, &c.text, &c.attrs} {
		if cap(*b) > 4<<20 {
			*b = nil
		}
	}
}

func (c *client) skipUngrouped() {
	c.skippedUngrouped.Add(1)
	c.logOnce("skip_ungrouped", "zoroval: skipped an ungrouped model call because captureUngrouped is false. "+
		"Use zoroval.Conversation(ctx, chatID), zoroval.StartTrace(ctx, name), or zoroval.Ignore(ctx).")
}

func (c *client) logOnce(key, message string) {
	if _, seen := c.logged.LoadOrStore(key, true); !seen {
		log.Print(message)
	}
}

func (c *client) flush(ctx context.Context) error {
	if c.disabled.Load() {
		return nil
	}
	c.out.hurry.Add(1)
	defer c.out.hurry.Add(-1)
	c.out.wake()
	c.out.wakeFlush()
	select {
	case c.poke <- struct{}{}:
	default:
	}
	target := c.sent.Load() + c.dropped.Load() + c.waiting.Load()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for c.waiting.Load() > 0 && c.sent.Load()+c.dropped.Load() < target {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.quit:
			return nil
		case <-tick.C:
		}
	}
	return nil
}

// pacer splits background work into short slices with a sleep between them. On a busy machine, and
// above all with one CPU, a long run of work would hold back the app's goroutines for up to 10 ms at
// a time. Sleeping, unlike runtime.Gosched, also lets the scheduler look at the network.
type pacer struct {
	client *client
	since  time.Time
	bytes  int // work since the last look at the clock
	pause  time.Duration
}

const (
	workSlice  = 100 * time.Microsecond
	paceStride = 2 << 10 // bytes of work between looks at the clock
)

// newPacer holds background work to a tenth of the CPU the app may use, and to half of one core. When
// more arrives than that can handle, traces are dropped: the app keeps its speed. The load test in
// speed_test.go is what this number comes from.
func newPacer(c *client) *pacer {
	pause := workSlice*10/time.Duration(runtime.GOMAXPROCS(0)) - workSlice
	return &pacer{client: c, pause: max(pause, workSlice)}
}

func (p *pacer) begin() { p.since, p.bytes = time.Now(), 0 }

// did counts work across all values, so many short texts pause as often as one long text.
func (p *pacer) did(bytes int) {
	if p == nil {
		return
	}
	if p.bytes += bytes; p.bytes >= paceStride {
		p.bytes = 0
		p.tick()
	}
}

func (p *pacer) tick() {
	if p == nil || time.Since(p.since) < workSlice || p.client.unpaced.Load() {
		return
	}
	time.Sleep(p.pause)
	p.since = time.Now()
}
