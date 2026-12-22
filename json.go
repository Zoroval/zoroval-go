package zoroval

import (
	"errors"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// A small JSON reader and writer. encoding/json cannot pause inside a large value, and the worker
// must never hold the CPU for long. Objects keep the order of their keys.
//
// Values are nil, bool, number, string, []any and object.
type (
	number string
	member struct {
		key   string
		value any
	}
	object []member
)

func (o object) get(key string) any {
	for i := range o {
		if o[i].key == key {
			return o[i].value
		}
	}
	return nil
}

func get(v any, path ...string) any {
	for _, key := range path {
		o, ok := v.(object)
		if !ok {
			return nil
		}
		v = o.get(key)
	}
	return v
}

func str(v any) string  { s, _ := v.(string); return s }
func list(v any) []any  { l, _ := v.([]any); return l }
func isTrue(v any) bool { b, _ := v.(bool); return b }
func num(v any) (float64, bool) {
	n, ok := v.(number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	return f, err == nil
}

var errJSON = errors.New("invalid JSON")

const maxDepth = 200

type parser struct {
	b    []byte
	i    int
	seen int  // position up to which work was counted
	keep bool // the values outlive b, so they need their own copy
	p    *pacer
}

// parseJSON reads b. The strings in the result point into b, so b must stay as it is while they are in
// use; keepJSON copies them.
func parseJSON(b []byte, p *pacer) (any, error) { return parse(&parser{b: b, p: p}) }

func keepJSON(b []byte, p *pacer) (any, error) { return parse(&parser{b: b, p: p, keep: true}) }

func parse(ps *parser) (any, error) {
	v, err := ps.value(0)
	if err == nil {
		if ps.space(); ps.i != len(ps.b) {
			err = errJSON
		}
	}
	return v, err
}

func (ps *parser) space() {
	for ps.i < len(ps.b) {
		switch ps.b[ps.i] {
		case ' ', '\n', '\r', '\t':
			ps.i++
		default:
			return
		}
	}
}

func (ps *parser) next() byte { // the next byte after white space; 0 at the end
	ps.space()
	if ps.i < len(ps.b) {
		return ps.b[ps.i]
	}
	return 0
}

func (ps *parser) value(depth int) (any, error) {
	if ps.i-ps.seen >= paceStride {
		ps.p.did(ps.i - ps.seen)
		ps.seen = ps.i
	}
	if depth > maxDepth {
		return nil, errJSON
	}
	switch c := ps.next(); {
	case c == '"':
		return ps.str()
	case c == '{':
		ps.i++
		o := object{}
		if ps.next() == '}' {
			ps.i++
			return o, nil
		}
		for {
			if ps.next() != '"' {
				return nil, errJSON
			}
			key, err := ps.str()
			if err != nil {
				return nil, err
			}
			if ps.next() != ':' {
				return nil, errJSON
			}
			ps.i++
			v, err := ps.value(depth + 1)
			if err != nil {
				return nil, err
			}
			o = append(o, member{key, v})
			end := ps.next()
			ps.i++
			if end == '}' {
				return o, nil
			}
			if end != ',' {
				return nil, errJSON
			}
		}
	case c == '[':
		ps.i++
		l := []any{}
		if ps.next() == ']' {
			ps.i++
			return l, nil
		}
		for {
			v, err := ps.value(depth + 1)
			if err != nil {
				return nil, err
			}
			l = append(l, v)
			end := ps.next()
			ps.i++
			if end == ']' {
				return l, nil
			}
			if end != ',' {
				return nil, errJSON
			}
		}
	case c == 't':
		return true, ps.word("true")
	case c == 'f':
		return false, ps.word("false")
	case c == 'n':
		return nil, ps.word("null")
	case c == '-' || c >= '0' && c <= '9':
		start := ps.i
		for ps.i < len(ps.b) {
			switch c := ps.b[ps.i]; {
			case c >= '0' && c <= '9', c == '-', c == '+', c == '.', c == 'e', c == 'E':
				ps.i++
				continue
			}
			break
		}
		text := string(ps.b[start:ps.i])
		if !validNumber(text) {
			return nil, errJSON
		}
		return number(text), nil
	}
	return nil, errJSON
}

// validNumber guards our own output: a number is written back exactly as it came.
func validNumber(s string) bool {
	i := 0
	digits := func() bool {
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		return i > start
	}
	if i < len(s) && s[i] == '-' {
		i++
	}
	if i < len(s) && s[i] == '0' {
		i++
	} else if !digits() {
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if !digits() {
			return false
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if !digits() {
			return false
		}
	}
	return i == len(s)
}

func (ps *parser) word(w string) error {
	if len(ps.b)-ps.i < len(w) || string(ps.b[ps.i:ps.i+len(w)]) != w {
		return errJSON
	}
	ps.i += len(w)
	return nil
}

func (ps *parser) str() (string, error) {
	ps.i++
	start := ps.i
	var out []byte // set once the string holds an escape
	for ps.i < len(ps.b) {
		if ps.i-ps.seen >= paceStride {
			ps.p.did(ps.i - ps.seen)
			ps.seen = ps.i
		}
		c := ps.b[ps.i]
		switch {
		case c == '"':
			end := ps.i
			ps.i++
			if out == nil {
				if ps.keep {
					return string(ps.b[start:end]), nil
				}
				return view(ps.b[start:end]), nil
			}
			return string(append(out, ps.b[start:end]...)), nil
		case c == '\\':
			if out == nil {
				out = make([]byte, 0, ps.i-start+64)
			}
			out = append(out, ps.b[start:ps.i]...)
			if ps.i+1 >= len(ps.b) {
				return "", errJSON
			}
			esc := ps.b[ps.i+1]
			ps.i += 2
			switch esc {
			case '"', '\\', '/':
				out = append(out, esc)
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'u':
				r, ok := ps.hex4()
				if !ok {
					return "", errJSON
				}
				if utf16.IsSurrogate(r) && ps.i+1 < len(ps.b) && ps.b[ps.i] == '\\' && ps.b[ps.i+1] == 'u' {
					back := ps.i
					ps.i += 2
					low, ok := ps.hex4()
					if !ok {
						return "", errJSON
					}
					if pair := utf16.DecodeRune(r, low); pair != utf8.RuneError {
						r = pair
					} else {
						ps.i = back
					}
				}
				out = utf8.AppendRune(out, r) // a lone surrogate becomes U+FFFD
			default:
				return "", errJSON
			}
			start = ps.i
		case c < 0x20:
			return "", errJSON
		default:
			ps.i++
		}
	}
	return "", errJSON
}

func (ps *parser) hex4() (rune, bool) {
	if ps.i+4 > len(ps.b) {
		return 0, false
	}
	n, err := strconv.ParseUint(string(ps.b[ps.i:ps.i+4]), 16, 16)
	ps.i += 4
	return rune(n), err == nil
}

// appendJSON writes v as JSON text.
func appendJSON(dst []byte, v any, p *pacer) []byte {
	switch v := v.(type) {
	case nil:
		return append(dst, "null"...)
	case bool:
		return strconv.AppendBool(dst, v)
	case number:
		return append(dst, v...)
	case string:
		return appendString(dst, v, p)
	case []any:
		dst = append(dst, '[')
		for i, item := range v {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendJSON(dst, item, p)
		}
		return append(dst, ']')
	case object:
		dst = append(dst, '{')
		for i, m := range v {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(appendString(dst, m.key, p), ':')
			dst = appendJSON(dst, m.value, p)
		}
		return append(dst, '}')
	}
	return append(dst, "null"...)
}

const hexDigits = "0123456789abcdef"

func appendString(dst []byte, s string, p *pacer) []byte {
	dst = append(dst, '"')
	start, seen := 0, 0
	for i := 0; i < len(s); {
		if i-seen >= paceStride {
			p.did(i - seen)
			seen = i
		}
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' && c < utf8.RuneSelf {
			i++
			continue
		}
		if c < utf8.RuneSelf {
			dst = append(dst, s[start:i]...)
			switch c {
			case '"', '\\':
				dst = append(dst, '\\', c)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&15])
			}
			i++
			start = i
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n == 1 { // not UTF-8
			dst = append(append(dst, s[start:i]...), "\ufffd"...)
			start = i + 1
		}
		i += n
	}
	p.did(len(s) - seen + 16)
	return append(append(dst, s[start:]...), '"')
}

// shrink cuts every string longer than limit bytes and says how many were cut.
func shrink(v any, limit int) any {
	switch v := v.(type) {
	case string:
		if len(v) <= limit {
			return v
		}
		end := limit
		for end > 0 && !utf8.RuneStart(v[end]) {
			end--
		}
		return v[:end] + "...[" + strconv.Itoa(len(v)-end) + " bytes truncated]"
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = shrink(v[i], limit)
		}
		return out
	case object:
		out := make(object, len(v))
		for i := range v {
			out[i] = member{v[i].key, shrink(v[i].value, limit)}
		}
		return out
	}
	return v
}

// fit writes v as JSON of at most limit bytes into dst, cutting long strings when needed. It returns
// the text and the bytes cut.
func fit(dst []byte, v any, limit int, p *pacer) ([]byte, int) {
	text := appendJSON(dst[:0], v, p)
	size := len(text)
	for each := limit / 2; len(text) > limit; each /= 2 {
		if each < 16 { // too many small fields
			head := string(text[:max(limit/4-64, 0)])
			text = appendJSON(text[:0], object{{"zoroval.truncated", true}, {"head", head}}, p)
			break
		}
		text = appendJSON(text[:0], shrink(v, each), p)
	}
	return text, size - len(text)
}

// view reads b as a string without a copy. b must not change while the string is in use.
func view(b []byte) string { return unsafe.String(unsafe.SliceData(b), len(b)) }
