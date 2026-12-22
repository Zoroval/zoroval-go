package zoroval

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"
)

// Built-in redaction: the level-1 rules every Zoroval SDK shares (level1.json). The shared patterns
// use look-around, which Go's regexp does not have, so each rule here is the same pattern taken
// apart: where a match may start (left), what it is (pattern), and what may follow it (the tail of
// the pattern, outside group 1). TestRulesMatchShared fails when the shared file changes.
//
// Text is scanned byte by byte for places a rule can start, and a pattern only ever looks at a short
// piece from there. That keeps the scan linear and lets it pause.

//go:embed level1.json
var level1JSON []byte

type rule struct {
	id, label string
	left      func(s []byte, i int) bool // may a match start at i
	pattern   *regexp.Regexp             // anchored; group 1 is the match
	reach     int                        // bytes the pattern may need to see
	validate  func(digits []byte) bool
	deny      *regexp.Regexp // the text before must not match
	require   *regexp.Regexp // the text before must match
}

type fold struct {
	From  [2]rune `json:"from"`
	To    rune    `json:"to"`
	Shift bool    `json:"shift"`
}

type ruleSet struct {
	rules       []rule
	folds       []fold
	integerKeys *regexp.Regexp
}

const contextWindow = 40 // characters before a match that deny and require look at

func digit(c byte) bool { return c >= '0' && c <= '9' }
func alnum(c byte) bool { return digit(c) || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }
func token(c byte) bool { return alnum(c) || c == '_' || c == '-' }
func at(s []byte, i int) byte {
	if i < 0 || i >= len(s) {
		return 0
	}
	return s[i]
}

const (
	tailWord = `(?:[^0-9A-Za-z]|\z)`
	// Not a word character, and not a space or dash with a digit behind it.
	tailRun = `(?:[^0-9A-Za-z \-]|[ \-](?:[^0-9]|\z)|\z)`
	// tailRun, and not a dot or comma with a digit behind it.
	tailAmount = `(?:[^0-9A-Za-z \-.,]|[ \-.,](?:[^0-9]|\z)|\z)`
	tailToken  = `(?:[^A-Za-z0-9_\-]|\z)`
	gap        = `(?:[ \t\-]|\r?\n)`
)

var rules = sync.OnceValue(func() *ruleSet {
	var doc struct {
		IntegerKeys string `json:"integer_keys"`
		Fold        []fold `json:"fold"`
		Rules       []struct {
			ID      string                   `json:"id"`
			Deny    struct{ Pattern string } `json:"deny_prefix"`
			Require struct{ Pattern string } `json:"require_prefix"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(level1JSON, &doc); err != nil {
		panic(err) // the file is part of the build
	}
	// In these three patterns the only look-around is "no letter before", at the start of a word.
	plain := func(p string) *regexp.Regexp {
		if strings.HasSuffix(p, "$") { // as in Python and at ingest: the end, or before a last line break
			p = strings.TrimSuffix(p, "$") + `\n?\z`
		}
		return regexp.MustCompile(strings.ReplaceAll(p, `(?<![a-z])`, `(?:^|[^a-z])`))
	}
	before := map[string][2]*regexp.Regexp{}
	for _, r := range doc.Rules {
		var pair [2]*regexp.Regexp
		if r.Deny.Pattern != "" {
			pair[0] = plain(r.Deny.Pattern)
		}
		if r.Require.Pattern != "" {
			pair[1] = plain(r.Require.Pattern)
		}
		before[r.ID] = pair
	}
	rx := func(core, tail string) *regexp.Regexp { return regexp.MustCompile(`^(` + core + `)` + tail) }
	noDecimal := func(s []byte, i int) bool { return !(at(s, i-1) == '.' && digit(at(s, i-2))) }
	noDigitGap := func(s []byte, i int) bool {
		return !((at(s, i-1) == ' ' || at(s, i-1) == '-') && digit(at(s, i-2)))
	}
	set := &ruleSet{folds: doc.Fold, integerKeys: plain(doc.IntegerKeys)}
	set.rules = []rule{
		{id: "secret", label: "[SECRET]"}, // matched by secretAt
		{id: "email", label: "[EMAIL]"},   // matched by emails
		{id: "card", label: "[CARD]", reach: 32, validate: luhn,
			left: func(s []byte, i int) bool {
				c, d := s[i], at(s, i+1)
				return (c >= '3' && c <= '6' || c == '2' && d >= '2' && d <= '7' || c == '8' && (d == '1' || d == '2')) &&
					!alnum(at(s, i-1)) && noDecimal(s, i)
			},
			pattern: rx(`[0-9]{4}(?:`+gap+`[0-9]{4}){3}`+gap+`[0-9]{3}|[0-9]{4}(?:`+gap+`[0-9]{4}){3}|[0-9]{4}`+gap+`[0-9]{6}`+gap+`[0-9]{4,5}|[0-9]{13,19}`, tailWord)},
		{id: "phone_international", label: "[PHONE]", reach: 72,
			left:    func(s []byte, i int) bool { return s[i] == '+' && !alnum(at(s, i-1)) && at(s, i-1) != '+' },
			pattern: rx(`\+[1-9](?:[ \-.]?\(?[0-9]\)?){7,14}`, `(?:[^0-9]|\z)`)},
		{id: "aadhaar", label: "[AADHAAR]", reach: 24, validate: verhoeff,
			left: func(s []byte, i int) bool {
				return s[i] >= '2' && s[i] <= '9' && !alnum(at(s, i-1)) && noDecimal(s, i) && noDigitGap(s, i) &&
					!(at(s, i-1) == '-' && alnum(at(s, i-2)))
			},
			pattern: rx(`[2-9][0-9]{3}(?:`+gap+`?[0-9]{4}){2}`, tailRun)},
		{id: "phone_india", label: "[PHONE]", reach: 24,
			left: func(s []byte, i int) bool {
				b, a := at(s, i-1), at(s, i-2)
				return digit(s[i]) && !alnum(b) && b != '+' && b != '#' && b != '_' && b != '.' && noDigitGap(s, i) &&
					!((b == '/' || b == '-') && (alnum(a) && !digit(a) || a == '_'))
			},
			pattern: rx(`(?:(?:91|0)[ \-]?)?(?:[6-9][0-9]{9}|[6-9][0-9]{4}[ \-][0-9]{5}|[6-9][0-9]{2}[ \-][0-9]{3}[ \-][0-9]{4})`, tailAmount)},
		{id: "pan", label: "[PAN]", reach: 12,
			left: func(s []byte, i int) bool {
				return alnum(s[i]) && !digit(s[i]) && digit(at(s, i+5)) && !alnum(at(s, i-1))
			},
			pattern: rx(`[A-Z]{3}[ABCFGHJLPT][A-Z][0-9]{4}[A-Z]|[a-z]{3}[abcfghjlpt][a-z][0-9]{4}[a-z]`, tailWord)},
	}
	for i := range set.rules {
		pair := before[set.rules[i].id]
		set.rules[i].deny, set.rules[i].require = pair[0], pair[1]
	}
	return set
})

var (
	secretToken = regexp.MustCompile(`^(sk-[A-Za-z0-9_\-]{20,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|whsec_[A-Za-z0-9]{24,}|` +
		`rzp_(?:live|test)_[A-Za-z0-9]{14,}|gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{40,}|glpat-[A-Za-z0-9_\-]{20,}|` +
		`(?:AKIA|ASIA)[0-9A-Z]{16}|xox[abposr]-[A-Za-z0-9\-]{10,}|AIza[0-9A-Za-z_\-]{35}|ya29\.[A-Za-z0-9_\-]{20,}|hf_[A-Za-z0-9]{30,}|` +
		`npm_[A-Za-z0-9]{36}|SG\.[A-Za-z0-9_\-]{22}\.[A-Za-z0-9_\-]{43}|zv_ingest_[a-z2-7]{12}_[0-9A-Za-z]{20,64}|` +
		`eyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]*)` + tailToken)
	bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/\-]{20,}=*`)
	basicToken  = regexp.MustCompile(`^[A-Za-z0-9+/]{16,}={0,2}`)
	pemBegin    = regexp.MustCompile(`^-----BEGIN [A-Z ]{0,30}PRIVATE KEY-----`)
	pemEnd      = regexp.MustCompile(`^-----END [A-Z ]{0,30}PRIVATE KEY-----`)
	emailAt     = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._%+\-]{0,63}@(?:[A-Za-z0-9\-]{1,63}\.){1,8}[A-Za-z]{2,24})(?:[^A-Za-z0-9\-]|\z)`)

	secretPrefixes = []string{"sk-", "sk_", "rk_", "whsec_", "rzp_", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-",
		"AKIA", "ASIA", "xox", "AIza", "ya29.", "hf_", "npm_", "SG.", "zv_ingest_", "eyJ"}
	secretFirst = func() (t [256]bool) {
		for _, prefix := range secretPrefixes {
			t[prefix[0]] = true
		}
		return t
	}()
)

// run returns the end of the bytes from i that satisfy in.
func run(s []byte, i int, in func(byte) bool) int {
	for i < len(s) && in(s[i]) {
		i++
	}
	return i
}

func hasPrefix(s []byte, i int, prefix string) bool {
	return i >= 0 && len(s)-i >= len(prefix) && string(s[i:i+len(prefix)]) == prefix
}

// secretAt returns the end of a secret that starts at i, or -1.
func secretAt(s []byte, i int) int {
	if s[i] == '-' && hasPrefix(s, i, "-----BEGIN ") {
		if m := pemBegin.Find(s[i:min(i+80, len(s))]); m != nil {
			end := run(s[:min(len(s), i+len(m)+16384)], i+len(m), func(c byte) bool {
				return alnum(c) || strings.IndexByte("+/=\\ \t\n\r\f\v", c) >= 0
			})
			if m := pemEnd.Find(s[end:min(end+80, len(s))]); m != nil {
				end += len(m)
			}
			return end
		}
	}
	if at(s, i-1) == ' ' {
		if hasPrefix(s, i-7, "Bearer ") || hasPrefix(s, i-7, "bearer ") {
			end := run(s, i, func(c byte) bool { return alnum(c) || strings.IndexByte("._~+/-=", c) >= 0 })
			if m := bearerToken.FindIndex(s[i:end]); m != nil {
				return i + m[1]
			}
		}
		if hasPrefix(s, i-21, "Authorization: Basic ") || hasPrefix(s, i-21, "authorization: Basic ") {
			end := run(s, i, func(c byte) bool { return alnum(c) || c == '+' || c == '/' || c == '=' })
			if m := basicToken.FindIndex(s[i:end]); m != nil {
				return i + m[1]
			}
		}
	}
	if !secretFirst[s[i]] || token(at(s, i-1)) {
		return -1
	}
	for _, prefix := range secretPrefixes {
		if hasPrefix(s, i, prefix) {
			end := run(s, i, func(c byte) bool { return token(c) || c == '.' })
			if m := secretToken.FindSubmatchIndex(s[i:min(end+1, len(s))]); m != nil {
				return i + m[3]
			}
			break
		}
	}
	return -1
}

func emailChar(c byte) bool {
	return alnum(c) || c == '.' || c == '_' || c == '%' || c == '+' || c == '-'
}

// emailBefore finds the email whose @ is at i and that starts at or after from.
func emailBefore(s []byte, from, i int) (int, int) {
	start := i
	for start > from && i-start < 64 && emailChar(s[start-1]) {
		start--
	}
	for ; start < i; start++ {
		if alnum(s[start]) && !alnum(at(s, start-1)) {
			if m := emailAt.FindSubmatchIndex(s[start:min(len(s), i+560)]); m != nil {
				return start, start + m[3]
			}
			return -1, -1 // the part after @ does not depend on the start
		}
	}
	return -1, -1
}

type hit struct{ start, end int }

func (r *rule) find(s []byte, context string, p *pacer) []hit {
	var hits []hit
	p.did(len(s) % paceStride)
	last := 0
	for i, seen := 0, 0; i < len(s); {
		if i-seen >= paceStride {
			p.did(i - seen)
			seen = i
		}
		start, end := i, -1
		switch {
		case r.id == "secret":
			end = secretAt(s, i)
		case r.id == "email":
			if s[i] == '@' {
				start, end = emailBefore(s, last, i)
			}
		case r.left(s, i):
			if m := r.pattern.FindSubmatchIndex(s[i:min(len(s), i+r.reach)]); m != nil {
				end = i + m[3]
			}
		}
		if end <= start {
			i++
			continue
		}
		if !r.accept(s, start, end, context) {
			i = max(end, i+1)
			continue
		}
		hits = append(hits, hit{start, end})
		i, last = end, end
	}
	return hits
}

func (r *rule) accept(s []byte, start, end int, context string) bool {
	if r.validate != nil {
		digits := make([]byte, 0, 32) // stays on the stack
		for _, c := range s[start:end] {
			if digit(c) {
				digits = append(digits, c)
			}
		}
		if !r.validate(digits) {
			return false
		}
	}
	if r.deny == nil && r.require == nil {
		return true
	}
	from := start
	n := 0
	for ; from > 0 && n < contextWindow; n++ {
		_, size := utf8.DecodeLastRune(s[:from])
		from -= size
	}
	text := string(s[from:start])
	if from == 0 && context != "" {
		text = context + text
		if extra := utf8.RuneCountInString(text) - contextWindow; extra > 0 {
			text = string([]rune(text)[extra:])
		}
	}
	text = strings.ToLower(text)
	return (r.deny == nil || !r.deny.MatchString(text)) && (r.require == nil || r.require.MatchString(text))
}

// shadow maps look-alike characters to ASCII. offsets[i] is where shadow byte i sits in text; nil
// means the shadow is the text itself.
func (rs *ruleSet) shadow(text string, p *pacer) (s []byte, offsets []int32) {
	folds := func(r rune) (rune, bool) {
		for _, f := range rs.folds {
			if r >= f.From[0] && r <= f.From[1] {
				if f.Shift {
					return f.To + r - f.From[0], true
				}
				return f.To, true
			}
		}
		return r, false
	}
	found, seen := false, 0
	for i, r := range text {
		if i-seen >= paceStride {
			p.did(i - seen)
			seen = i
		}
		if r >= utf8.RuneSelf {
			if _, found = folds(r); found {
				break
			}
		}
	}
	if !found {
		return unsafe.Slice(unsafe.StringData(text), len(text)), nil // only ever read
	}
	seen = 0
	for i, r := range text {
		if i-seen >= paceStride {
			p.did(i - seen)
			seen = i
		}
		if r >= utf8.RuneSelf {
			if to, ok := folds(r); ok {
				s, offsets = append(s, byte(to)), append(offsets, int32(i))
				continue
			}
		}
		_, n := utf8.DecodeRuneInString(text[i:])
		for j := 0; j < n; j++ {
			s, offsets = append(s, text[i+j]), append(offsets, int32(i+j))
		}
	}
	return s, append(offsets, int32(len(text)))
}

// redactText replaces level-1 values with labels. key is the object key the text sits under.
func redactText(text, key string, p *pacer) string {
	if len(text) < 6 { // shorter than any value
		return text
	}
	rs := rules()
	context := ""
	if key != "" {
		context = strings.ToLower(key) + ": "
	}
	s, offsets := rs.shadow(text, p)
	for i := range rs.rules {
		r := &rs.rules[i]
		hits := r.find(s, context, p)
		if len(hits) == 0 {
			continue
		}
		var out strings.Builder
		out.Grow(len(text) + len(hits)*len(r.label))
		last := 0
		for _, h := range hits {
			start, end := h.start, h.end
			if offsets != nil {
				start, end = int(offsets[start]), int(offsets[end])
			}
			out.WriteString(text[last:start])
			out.WriteString(r.label)
			last = end
		}
		out.WriteString(text[last:])
		text = out.String()
		s, offsets = rs.shadow(text, p)
	}
	return text
}

func luhn(d []byte) bool {
	total := 0
	for i := range d {
		n := int(d[len(d)-1-i] - '0')
		if i%2 == 1 {
			if n *= 2; n > 9 {
				n -= 9
			}
		}
		total += n
	}
	return total%10 == 0
}

var (
	verhoeffD = [10]string{"0123456789", "1234067895", "2340178956", "3401289567", "4012395678", "5987604321", "6598710432", "7659821043", "8765932104", "9876543210"}
	verhoeffP = [8]string{"0123456789", "1576283094", "5803796142", "8916043527", "9453126870", "4286573901", "2793806415", "7046913258"}
)

func verhoeff(d []byte) bool {
	c := byte('0')
	for i := range d {
		c = verhoeffD[c-'0'][verhoeffP[i%8][d[len(d)-1-i]-'0']-'0']
	}
	return c == '0'
}

// redact cleans every text in v. ok is false when the value must not be sent.
func (c *config) redact(v any, p *pacer) (out any, changed, ok bool) {
	if !c.redactBasic && c.redactFunc == nil {
		return v, false, true
	}
	defer func() {
		if recover() != nil { // the app's function panicked
			out, changed, ok = nil, true, false
		}
	}()
	out, changed = c.walk(v, "", p)
	return out, changed, true
}

func (c *config) clean(text, key string, p *pacer) string {
	if c.redactBasic {
		text = redactText(text, key, p)
	}
	if c.redactFunc != nil {
		text = c.redactFunc(text)
	}
	return text
}

// walk cleans v in place: the worker owns every value it reads.
func (c *config) walk(value any, key string, p *pacer) (any, bool) {
	switch v := value.(type) {
	case string:
		if text := c.clean(v, key, p); text != v {
			return text, true
		}
	case number:
		// An integer is far more often an amount or an id than a phone or card number, so it is only
		// looked at under a key that names one.
		if c.redactBasic && len(strings.TrimPrefix(string(v), "-")) >= 10 && !strings.ContainsAny(string(v), ".eE") &&
			key != "" && rules().integerKeys.MatchString(strings.ToLower(key)) {
			if text := redactText(string(v), key, p); text != string(v) {
				return text, true
			}
		}
	case []any:
		changed := false
		for i := range v {
			if item, hit := c.walk(v[i], key, p); hit {
				v[i], changed = item, true
			}
		}
		return value, changed
	case object:
		changed := false
		for i := range v {
			if item, hit := c.walk(v[i].value, v[i].key, p); hit {
				v[i].value, changed = item, true
			}
		}
		return value, changed
	}
	return value, false
}
