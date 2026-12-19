package egress

import (
	"errors"
	"path"
	"strings"
	"time"
)

// TimeLayout is the {time} format (UTC).
const TimeLayout = "2006-01-02T150405"

// PathVars fill filepath templates (Architecture §6).
type PathVars struct {
	RoomName          string
	RoomID            string
	Time              time.Time
	PublisherIdentity string
	TrackID           string
	TrackType         string // audio | video
}

// ErrBadPath is returned for filepaths that would leave the output root.
var ErrBadPath = errors.New("invalid filepath")

// ResolvePath expands a filepath template into a relative, slash-separated
// object key. An empty template (or one ending in "/") gets a default name
// ({room_name}-{time}, plus the track or identity for track and participant
// egress); a missing extension gets ext (".mp4"). Absolute paths are made
// relative and ".." is refused, so the result always stays under the output
// root or bucket.
func ResolvePath(tmpl string, v PathVars, ext string) (string, error) {
	if tmpl == "" || strings.HasSuffix(tmpl, "/") {
		name := "{room_name}-{time}"
		switch {
		case v.TrackID != "":
			name = "{room_name}-{track_id}-{time}"
		case v.PublisherIdentity != "":
			name = "{room_name}-{publisher_identity}-{time}"
		}
		tmpl += name
	}
	r := strings.NewReplacer(
		"{room_name}", safeSegment(v.RoomName),
		"{room_id}", safeSegment(v.RoomID),
		"{time}", v.Time.UTC().Format(TimeLayout),
		"{publisher_identity}", safeSegment(v.PublisherIdentity),
		"{track_id}", safeSegment(v.TrackID),
		"{track_type}", safeSegment(v.TrackType),
	)
	p := r.Replace(strings.ReplaceAll(tmpl, "\\", "/"))
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", ErrBadPath
		}
	}
	p = strings.TrimLeft(path.Clean("/"+p), "/")
	if p == "" || p == "." {
		return "", ErrBadPath
	}
	if path.Ext(p) == "" && ext != "" {
		p += ext
	}
	return p, nil
}

// safeSegment keeps a template value inside one path segment.
func safeSegment(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '/' || r == '\\' || r < 0x20:
			return '_'
		}
		return r
	}, s)
	if s == "." || s == ".." {
		return "_"
	}
	return s
}
