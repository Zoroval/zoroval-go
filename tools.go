package zoroval

import (
	"strings"
	"time"
)

// Linking tool runs to the calls the model asked for. The reply is read in the background, and a
// streamed one is often still open while the tool runs, so a run that finds no call waits a moment.

const (
	callsKept = 1024
	callsLive = 10 * time.Minute
	toolWait  = 3 * time.Second
)

type askedCall struct {
	id, name, arguments string
	trace               traceID
	conversation        string
	at                  time.Time
}

type heldTool struct {
	run   *Observation
	until time.Time
}

type toolLinks struct {
	asked []askedCall
	held  []heldTool
}

func (t *toolLinks) waiting() int { return len(t.held) }

// ask remembers the tool calls of a reply. The strings are copied: they point into a reused buffer.
func (t *toolLinks) ask(s *span, calls []toolCall) {
	now := time.Now()
	for _, c := range calls {
		if id, name := str(c.id), str(c.name); id != "" && name != "" {
			t.asked = append(t.asked, askedCall{strings.Clone(id), strings.Clone(name), strings.Clone(str(c.arguments)), s.trace, s.conversation, now})
		}
	}
	drop := max(len(t.asked)-callsKept, 0)
	for drop < len(t.asked) && now.Sub(t.asked[drop].at) > callsLive {
		drop++
	}
	t.asked = append(t.asked[:0], t.asked[drop:]...)
}

// claim finds the one call this run answers. Two that fit equally well are left alone: a wrong link is
// worse than none. The reply that asked for this run may not have been read yet, so at first only a call
// from the same turn with the same arguments counts. An older call that was never run must not be taken
// for it. Once the run has waited (waited is true), any single call of that name in the chat will do.
func (t *toolLinks) claim(o *Observation, waited bool) bool {
	conversation := ""
	if o.self.conversation != nil {
		conversation = conversationID(o.self.conversation.id)
	}
	var fits []int
	for i, a := range t.asked {
		same := a.trace == o.self.trace && sameJSON(a.arguments, o.input)
		if a.name == o.name && (same || waited && (a.trace == o.self.trace || conversation != "" && a.conversation == conversation)) {
			fits = append(fits, i)
		}
	}
	if len(fits) > 1 {
		var same []int
		for _, i := range fits {
			if sameJSON(t.asked[i].arguments, o.input) {
				same = append(same, i)
			}
		}
		fits = same
	}
	if len(fits) != 1 {
		return false
	}
	o.callID = t.asked[fits[0]].id
	t.asked = append(t.asked[:fits[0]], t.asked[fits[0]+1:]...)
	return true
}

func (t *toolLinks) hold(o *Observation) {
	t.held = append(t.held, heldTool{o, time.Now().Add(toolWait)})
}

func (t *toolLinks) release(c *client, all bool, p *pacer) {
	now, keepers := time.Now(), t.held[:0]
	for _, h := range t.held {
		waited := all || !now.Before(h.until)
		if !t.claim(h.run, waited) && !waited {
			keepers = append(keepers, h)
			continue
		}
		if s := c.readObservation(h.run, p); keep(s, c.cfg.sampleRate) {
			c.queue(s.encode(p))
		} else {
			c.waiting.Add(-1)
		}
	}
	clear(t.held[len(keepers):])
	t.held = keepers
}

func sameJSON(a, b string) bool {
	x, err := parseJSON([]byte(a), nil)
	if err != nil {
		return a == b
	}
	y, err := parseJSON([]byte(b), nil)
	return err == nil && sameValue(x, y)
}

func sameValue(a, b any) bool {
	switch a := a.(type) {
	case object:
		b, ok := b.(object)
		if !ok || len(a) != len(b) {
			return false
		}
		for _, m := range a {
			if !sameValue(m.value, b.get(m.key)) {
				return false
			}
		}
		return true
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !sameValue(a[i], b[i]) {
				return false
			}
		}
		return true
	}
	if _, ok := b.(object); ok { // not comparable with ==
		return false
	}
	if _, ok := b.([]any); ok {
		return false
	}
	return a == b
}
