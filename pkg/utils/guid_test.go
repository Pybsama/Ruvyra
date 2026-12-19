package utils

import (
	"strings"
	"testing"
)

func TestNewGUID(t *testing.T) {
	seen := make(map[string]struct{}, 1000)
	for i := 0; i < 1000; i++ {
		id := NewGUID(RoomPrefix)
		if !strings.HasPrefix(id, RoomPrefix) {
			t.Fatalf("missing prefix: %s", id)
		}
		if len(id) != len(RoomPrefix)+guidLength {
			t.Fatalf("bad length: %s", id)
		}
		for _, c := range id[len(RoomPrefix):] {
			if !strings.ContainsRune(base62Alphabet, c) {
				t.Fatalf("non-base62 char %q in %s", c, id)
			}
		}
		if _, ok := seen[id]; ok {
			t.Fatalf("duplicate id %s", id)
		}
		seen[id] = struct{}{}
	}
}
