package zoroval

import "strings"

// media is one image, audio clip or file inside a message. Every provider reader describes what it
// found with this type and nothing else decides what happens to it, so storing media later means
// changing part and nothing in the readers or in the capture path.
type media struct {
	kind string // image, audio, video or file
	uri  string // where the provider reads it from, or a data: URL that holds the bytes
	mime string // when the provider says
	data string // base64 bytes given inline
}

// part is the message part that is sent. The bytes stay in the app: a placeholder keeps the shape of
// the message, with the link when there is one.
func (m media) part() object {
	o := object{{"type", m.kind}, {"content", "[" + m.kind + " omitted]"}}
	if m.uri != "" && !strings.HasPrefix(m.uri, "data:") {
		o = append(o, member{"uri", m.uri})
	}
	return o
}

// stripInlineMedia replaces media bytes inside free-form values (tool results, citations) and leaves
// out the providers' encrypted blobs.
func stripInlineMedia(v any) any {
	switch v := v.(type) {
	case string:
		if strings.HasPrefix(v, "data:") {
			return "[media omitted]"
		}
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = stripInlineMedia(v[i])
		}
		return out
	case object:
		out := make(object, 0, len(v))
		for _, m := range v {
			switch m.key {
			case "encrypted_content", "encrypted_index", "encrypted_stdout":
				continue
			case "data":
				if v.get("type") == "base64" {
					m.value = "[base64 omitted]"
				}
			}
			out = append(out, member{m.key, stripInlineMedia(m.value)})
		}
		return out
	}
	return v
}
