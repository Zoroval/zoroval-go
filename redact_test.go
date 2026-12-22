package zoroval

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The rules in redact.go are the shared patterns taken apart by hand. When this fails, compare the
// changed pattern with its rule, run the new corpus, then update the sum.
func TestRulesMatchShared(t *testing.T) {
	sum := sha256.Sum256(level1JSON)
	if got := hex.EncodeToString(sum[:]); got != "11a6a4338cf6ea89633659059ca8d71bdfafd74c88bf8896ef1313d076e6b2fc" {
		t.Fatalf("level1.json changed: %s", got)
	}
}

func TestRedactionCorpus(t *testing.T) {
	raw, err := os.ReadFile("testdata/level1_corpus.json")
	if err != nil {
		t.Fatal(err)
	}
	type sample struct {
		ID, Text, Expect string
	}
	type value struct {
		ID            string
		Value, Expect json.RawMessage
	}
	var corpus struct {
		MustRedact       []sample `json:"must_redact"`
		MustKeep         []sample `json:"must_keep"`
		ValuesMustRedact []value  `json:"values_must_redact"`
		ValuesMustKeep   []value  `json:"values_must_keep"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	check := func(id, text, want string) {
		t.Helper()
		if got := redactText(text, "", nil); got != want {
			t.Errorf("%s:\n text %q\n got  %q\n want %q", id, text, got, want)
		}
	}
	for _, s := range corpus.MustRedact {
		check(s.ID, s.Text, s.Expect)
	}
	for _, s := range corpus.MustKeep {
		check(s.ID, s.Text, s.Text)
	}
	cfg := &config{redactBasic: true}
	values := func(id string, in, want json.RawMessage) {
		t.Helper()
		v, err := parseJSON(in, nil)
		if err != nil {
			t.Fatal(id, err)
		}
		w, _ := parseJSON(want, nil)
		out, _, ok := cfg.redact(v, nil)
		if got, want := string(appendJSON(nil, out, nil)), string(appendJSON(nil, w, nil)); !ok || got != want {
			t.Errorf("%s:\n got  %s\n want %s", id, got, want)
		}
	}
	for _, s := range corpus.ValuesMustRedact {
		values(s.ID, s.Value, s.Expect)
	}
	for _, s := range corpus.ValuesMustKeep {
		values(s.ID, s.Value, s.Value)
	}
	if n := len(corpus.MustRedact) + len(corpus.MustKeep) + len(corpus.ValuesMustRedact) + len(corpus.ValuesMustKeep); n < 200 {
		t.Fatalf("corpus too small: %d", n)
	}
}

// Random texts with the answers of the Python SDK, which ingest shares. See testdata/python_redaction.py.
func TestRedactionMatchesPython(t *testing.T) {
	f, err := os.Open("testdata/python_redaction.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var samples [][3]string // key, text, answer
	if err := json.NewDecoder(z).Decode(&samples); err != nil || len(samples) < 1000 {
		t.Fatal(len(samples), err)
	}
	for _, s := range samples {
		if got := redactText(s[1], s[0], nil); got != s[2] {
			t.Fatalf("under %q\n text   %q\n go     %q\n python %q", s[0], s[1], got, s[2])
		}
	}
}

func TestRedactFuncPanicDropsField(t *testing.T) {
	cfg := &config{redactFunc: func(string) string { panic("no") }}
	if out, changed, ok := cfg.redact("secret", nil); ok || !changed || out != nil {
		t.Fatal(out, changed, ok)
	}
}

func FuzzJSON(f *testing.F) {
	for _, s := range []string{`{"a":[1,-2.5e3,"x\u00e9\ud83d\ude00\n",null,true]}`, `"\ud800"`, `[01]`, `{"a":1,}`, "\"\xff\"", ` [ ] `, `1.`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, err := parseJSON([]byte(s), nil)
		if deep := strings.Count(s, "[")+strings.Count(s, "{") > maxDepth; deep {
			return
		}
		if (err == nil) != json.Valid([]byte(s)) {
			t.Fatalf("%q: we say %v, encoding/json says %v", s, err, json.Valid([]byte(s)))
		}
		if err != nil {
			return
		}
		out := appendJSON(nil, v, nil)
		var a, b any
		if json.Unmarshal([]byte(s), &a) != nil { // a number too large for a float
			return
		}
		if err := json.Unmarshal(out, &b); err != nil {
			t.Fatalf("%q became %q: %v", s, out, err)
		}
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		if string(x) != string(y) {
			t.Fatalf("%q: %s != %s", s, x, y)
		}
	})
}
