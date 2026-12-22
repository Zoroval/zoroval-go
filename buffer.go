package zoroval

import (
	"slices"
	"sync"
	"sync/atomic"
)

// Captured bytes are kept in fixed chunks that are reused, so capturing a call makes almost no
// garbage: the garbage collector is shared with the app.
const chunkSize = 32 << 10

type chunk struct {
	n    int
	data [chunkSize]byte
}

var chunkPool = sync.Pool{New: func() any { return new(chunk) }}

// budget caps the captured bytes held by the whole process.
type budget struct {
	used atomic.Int64
	max  int64
}

func (b *budget) take(n int64) bool {
	if b.used.Add(n) > b.max {
		b.used.Add(-n)
		return false
	}
	return true
}

// buffer is an append-only copy of bytes that passed by. Over its cap, or when the process is over
// budget, it lets go of everything and marks itself overflowed: half a JSON body is of no use.
type buffer struct {
	budget *budget
	max    int64
	chunks []*chunk
	size   int64
	over   bool
}

func (b *buffer) write(p []byte) {
	if b.over {
		return
	}
	if b.size+int64(len(p)) > b.max {
		b.overflow()
		return
	}
	b.size += int64(len(p))
	for len(p) > 0 {
		var last *chunk
		if k := len(b.chunks); k > 0 {
			last = b.chunks[k-1]
		}
		if last == nil || last.n == chunkSize {
			if !b.budget.take(chunkSize) {
				b.overflow()
				return
			}
			last = chunkPool.Get().(*chunk)
			last.n = 0
			b.chunks = append(b.chunks, last)
		}
		n := copy(last.data[last.n:], p)
		last.n += n
		p = p[n:]
	}
}

func (b *buffer) overflow() {
	b.release()
	b.over = true
}

// release gives the chunks back. The buffer is empty afterwards.
func (b *buffer) release() {
	for i, c := range b.chunks {
		chunkPool.Put(c)
		b.chunks[i] = nil
	}
	b.budget.used.Add(-int64(len(b.chunks)) * chunkSize)
	b.chunks, b.size = b.chunks[:0], 0
}

// appendTo copies the content to dst. Worker only.
func (b *buffer) appendTo(dst []byte, p *pacer) []byte {
	dst = slices.Grow(dst, int(b.size))
	for _, c := range b.chunks {
		dst = append(dst, c.data[:c.n]...)
		p.tick()
	}
	return dst
}
