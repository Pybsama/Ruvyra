// Package egress holds the server side of recording and streaming
// (Architecture §6, §8, §9): the egress record store, the manager that turns
// EgressService calls into worker jobs, and helpers shared with the egress
// worker (filepath templates, redaction).
package egress

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Redacted replaces secrets in URLs and requests.
const Redacted = "{redacted}"

// RedactStreamURL hides the stream key (the last path segment) and any
// credentials in a stream URL, e.g. rtmp://a.rtmp.youtube.com/live2/abcd →
// rtmp://a.rtmp.youtube.com/live2/{redacted}. Unparseable input is redacted
// completely.
func RedactStreamURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return Redacted
	}
	if u.User != nil {
		u.User = url.User(Redacted)
	}
	// The last non-empty segment is the key. A single segment could be the
	// app or the key; redact it too rather than guess.
	if i := strings.LastIndex(u.Path, "/"); i >= 0 && i < len(u.Path)-1 {
		u.Path = u.Path[:i+1] + Redacted
	}
	u.RawQuery = ""
	u.Fragment = ""
	out := u.String()
	// url.String escapes the braces; keep the marker readable.
	return strings.NewReplacer("%7B", "{", "%7D", "}").Replace(out)
}

// RedactRequest returns the start request as stored in EgressInfo.request:
// S3 credentials removed and stream keys hidden.
func RedactRequest(req any) json.RawMessage {
	b, err := json.Marshal(req)
	if err != nil {
		return nil
	}
	var m any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	redactValue(m, "")
	out, _ := json.Marshal(m)
	return out
}

func redactValue(v any, key string) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			switch k {
			case "access_key", "secret":
				if s, ok := child.(string); ok && s != "" {
					t[k] = Redacted
				}
			case "urls", "add_output_urls":
				if list, ok := child.([]any); ok {
					for i, u := range list {
						if s, ok := u.(string); ok {
							list[i] = RedactStreamURL(s)
						}
					}
				}
			default:
				redactValue(child, k)
			}
		}
	case []any:
		for _, child := range t {
			redactValue(child, key)
		}
	}
}

// RedactInfo hides stream keys in an EgressInfo's stream results (workers
// already send redacted URLs; this guards the API answer).
func RedactInfo(info *protocol.EgressInfo) {
	for _, s := range info.StreamResults {
		if s != nil && !strings.Contains(s.URL, Redacted) {
			s.URL = RedactStreamURL(s.URL)
		}
	}
}
