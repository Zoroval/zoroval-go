package zoroval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func prompt(size int) []byte {
	turn := `{"role":"user","content":"Please check my booking for Friday, ref 48213, and mail joe@site.com or call +91 98765 43210.\nThanks \"a lot\""},`
	return []byte(`{"model":"gpt-5","messages":[` + strings.Repeat(turn, size/len(turn)) + `{"role":"user","content":"ok"}]}`)
}

func at99(d []time.Duration) (p50, p99 time.Duration) {
	slices.Sort(d)
	return d[len(d)/2], d[len(d)*99/100]
}

// BenchmarkInsideCall reports the time one model call takes with a provider that answers at once, so
// the difference between bare and traced is what tracing adds inside the call. The worker finishes
// each call before the next one starts: every call is really captured.
func BenchmarkInsideCall(b *testing.B) {
	reply := strings.Repeat("x", 2048)
	next := func(r *http.Request) (*http.Response, error) {
		_, _ = io.CopyBuffer(struct{ io.Writer }{io.Discard}, struct{ io.Reader }{r.Body}, make([]byte, 32<<10))
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	}
	buf := make([]byte, 4096)
	for _, size := range []int{10 << 10, 100 << 10, 1 << 20} {
		body := prompt(size)
		for _, mode := range []string{"bare", "traced", "traced+redaction"} {
			b.Run(fmt.Sprintf("%dKB/%s", size>>10, mode), func(b *testing.B) {
				call := next
				if mode != "bare" {
					g := httptestDiscard(b)
					opts := []Option{}
					if mode == "traced+redaction" {
						opts = append(opts, WithBasicRedaction())
					}
					begin(b, g, opts...)
					active.Load().unpaced.Store(true) // only to make the benchmark shorter
					call = func(r *http.Request) (*http.Response, error) { return capture(r, next) }
				}
				times := make([]time.Duration, 0, b.N)
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", bytes.NewReader(body))
					start := time.Now()
					resp, _ := call(req)
					for {
						if _, err := resp.Body.Read(buf); err != nil {
							break
						}
					}
					resp.Body.Close()
					times = append(times, time.Since(start))
					if c := active.Load(); c != nil && mode != "bare" {
						for c.budget.used.Load() > 0 {
							time.Sleep(20 * time.Microsecond)
						}
					}
				}
				p50, p99 := at99(times)
				b.ReportMetric(float64(p50.Nanoseconds())/1000, "p50-us")
				b.ReportMetric(float64(p99.Nanoseconds())/1000, "p99-us")
				b.ReportMetric(0, "ns/op")
				if c := active.Load(); c != nil && mode != "bare" && c.dropped.Load() > 0 {
					b.Fatal("dropped", c.dropped.Load())
				}
			})
		}
	}
}

// BenchmarkCapacity reports how much prompt text the background can handle within its share of the CPU.
// More than this for a long time means dropped traces.
func BenchmarkCapacity(b *testing.B) {
	body := prompt(1 << 20)
	answer := roundTrip(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(chatReply))}, nil
	})
	for _, procs := range []int{1, 2, 4} {
		if procs > runtime.NumCPU() {
			continue
		}
		b.Run(fmt.Sprintf("cpus=%d", procs), func(b *testing.B) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
			begin(b, httptestDiscard(b), WithBasicRedaction())
			start := time.Now()
			for i := 0; i < b.N; i++ {
				req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", bytes.NewReader(body))
				resp, _ := Transport(answer).RoundTrip(req)
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			_ = Flush(context.Background())
			b.ReportMetric(float64(b.N)/time.Since(start).Seconds(), "MB/s")
			b.ReportMetric(0, "ns/op")
			if s := Status(); s.Dropped+s.Trimmed > 0 {
				b.Fatalf("%+v", s)
			}
		})
	}
}

func httptestDiscard(t testing.TB) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) })}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { s.Close() })
	return "http://" + l.Addr().String()
}

// The fake provider and gateway run in their own process, so they do not use the app's CPU.
func TestMain(m *testing.M) {
	if os.Getenv("ZOROVAL_FAKE_PROVIDER") == "1" {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			panic(err)
		}
		fmt.Println(l.Addr())
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); os.Exit(0) }() // stops with its parent
		_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.HasSuffix(r.URL.Path, "/traces") {
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 0; i < 10; i++ {
				fmt.Fprintf(w, "data: {\"id\":\"c\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"word %d \"}}]}\n\n", i)
				w.(http.Flusher).Flush()
				time.Sleep(2 * time.Millisecond)
			}
		}))
		os.Exit(0)
	}
	if url := os.Getenv("ZOROVAL_STOP_TEST"); url != "" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		Init()
		hc := &http.Client{Transport: Transport(nil)}
		calls := 0
		for ctx.Err() == nil {
			resp, err := hc.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","messages":[]}`))
			if err != nil {
				panic(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			calls++
			time.Sleep(5 * time.Millisecond)
		}
		_ = Shutdown(context.Background())
		fmt.Println(calls)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type node struct {
	next *node
	data [40]byte
}

// TestSpeedUnderLoad is the hardest case: one CPU, a live heap of about 200 MB, 1 MB prompts with
// redaction. It alternates tracing off and on and prints how long small calls take meanwhile.
// ZOROVAL_LOAD_TEST picks the load: heavy (about 10 MB of prompts a second), light (1 MB), or bare
// (heavy, but the app itself makes no garbage, which no real app does). The numbers need a quiet machine, so it does not judge them in CI.
func TestSpeedUnderLoad(t *testing.T) {
	load := os.Getenv("ZOROVAL_LOAD_TEST")
	if load == "" {
		t.Skip("set ZOROVAL_LOAD_TEST to heavy, light or bare")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "ZOROVAL_FAKE_PROVIDER=1")
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); _ = cmd.Wait() }()
	line := make([]byte, 64)
	n, err := out.Read(line)
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + strings.TrimSpace(string(line[:n]))
	var heap *node
	for i := 0; i < 4_000_000; i++ {
		heap = &node{next: heap}
	}
	defer runtime.KeepAlive(heap)

	big, small := prompt(1<<20), prompt(2<<10)
	var chat struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(big, &chat); err != nil {
		t.Fatal(err)
	}
	every := 20 // about 10 large prompts a second
	if load == "light" {
		every = 200 // about 1 a second
	}
	hc := &http.Client{Transport: Transport(&http.Transport{MaxIdleConnsPerHost: 100})}
	first, total := map[bool][]time.Duration{}, map[bool][]time.Duration{}
	perRound := map[bool][]time.Duration{}
	const rounds, length = 12, 4 * time.Second
	for round := -1; round < rounds; round++ { // round -1 warms up and is not counted
		on := round%4 == 1 || round%4 == 2 // off on on off: a slow drift hits both the same
		from := len(first[on])
		if on {
			Init(WithAPIKey(testKey), WithIngestURL(url), WithBasicRedaction())
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		send := func(body []byte, keep bool) {
			defer wg.Done()
			start := time.Now()
			resp, err := hc.Post(url+"/v1/chat/completions", "application/json", bytes.NewReader(body))
			if err != nil {
				t.Error(err)
				return
			}
			buf := make([]byte, 4096)
			_, _ = resp.Body.Read(buf)
			ttft := time.Since(start)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if keep {
				mu.Lock()
				first[on], total[on] = append(first[on], ttft), append(total[on], time.Since(start))
				mu.Unlock()
			}
		}
		runtime.GC()
		begun := time.Now()
		for i := 0; time.Since(begun) < length; i++ {
			wg.Add(1)
			go send(small, true)
			if i%every == 0 {
				wg.Add(1)
				body := big
				if load != "bare" { // what a client library does for every call
					body, _ = json.Marshal(chat)
				}
				go send(body, false)
			}
			time.Sleep(5 * time.Millisecond)
		}
		wg.Wait()
		if on {
			if s := Status(); s.Dropped+s.Trimmed > 0 {
				t.Errorf("round %d: %+v", round, s)
			}
			_ = Shutdown(context.Background())
		}
		if round < 0 {
			clear(first)
			clear(total)
			continue
		}
		_, p99 := at99(slices.Clone(first[on][from:]))
		perRound[on] = append(perRound[on], p99.Round(10*time.Microsecond))
	}
	for _, on := range []bool{false, true} {
		f50, f99 := at99(first[on])
		t50, t99 := at99(total[on])
		t.Logf("tracing %-5v first token p99 by round %v", on, perRound[on])
		t.Logf("tracing %-5v calls %d | first token p50 %v p99 %v | whole call p50 %v p99 %v", on, len(first[on]), f50, f99, t50, t99)
	}
}
