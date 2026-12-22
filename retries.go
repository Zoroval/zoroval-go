package zoroval

import "time"

// The official clients try a failed call again below the app's code, so each try is seen on its own. A
// failed try waits here for the next one: when that comes, the two are one model call that started with
// the first try. A failure that is not tried again is sent after a while, or at once on Flush.

const retryWait = 75 * time.Second // the clients wait at most a minute between tries

type retryKey struct {
	trace traceID
	span  spanID
	host  string
	body  uint64
}

type failedTry struct {
	key   retryKey
	start time.Time
	until time.Time
	span  []byte
}

type retries struct{ failed []failedTry }

func (r *retries) waiting() int { return len(r.failed) }

// earlier returns when the call really started, and forgets the failed try that k repeats.
func (r *retries) earlier(c *client, k *call) time.Time {
	if k.attempt == "0" {
		return k.start
	}
	for i, f := range r.failed {
		if f.key == k.key {
			r.failed = append(r.failed[:i], r.failed[i+1:]...)
			c.waiting.Add(-1)
			return f.start
		}
	}
	return k.start
}

// hold keeps the span of a try that the client may repeat.
func (r *retries) hold(k *call, span []byte) bool {
	again := k.err != "" || k.status == 408 || k.status == 409 || k.status == 429 || k.status >= 500
	if k.attempt == "" || k.key == (retryKey{}) || !again || len(r.failed) >= 256 {
		return false
	}
	r.failed = append(r.failed, failedTry{k.key, k.start, time.Now().Add(retryWait), span})
	return true
}

func (r *retries) release(c *client, all bool) {
	now, keep := time.Now(), r.failed[:0]
	for _, f := range r.failed {
		if all || now.After(f.until) {
			c.queue(f.span)
		} else {
			keep = append(keep, f)
		}
	}
	clear(r.failed[len(keep):])
	r.failed = keep
}
