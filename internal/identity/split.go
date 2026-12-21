package identity

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
)

// The historical split lock uses Python's default (spaced, ASCII-escaped)
// encoding rather than the compact UTF-8 approval format.
func SplitLock(practice, exam []string, groups map[string]string) map[string]any {
	sorted := func(ids []string) []string { out := slices.Clone(ids); slices.Sort(out); return out }
	practice, exam = sorted(practice), sorted(exam)
	list := func(ids []string) []byte {
		b := []byte{'['}
		for i, id := range ids {
			if i != 0 {
				b = append(b, ',', ' ')
			}
			b = quote(b, id, true)
		}
		return append(b, ']')
	}
	values := map[string]any{}
	var b []byte
	for i, id := range slices.Sorted(maps.Keys(groups)) {
		if i != 0 {
			b = append(b, ',', ' ')
		}
		b = quote(b, id, true)
		b = append(b, ':', ' ')
		b = quote(b, groups[id], true)
		values[id] = groups[id]
	}
	data := fmt.Sprintf(`{"exam": %s, "groups": {%s}, "practice": %s}`, list(exam), b, list(practice))
	return map[string]any{"hash": fmt.Sprintf("%x", sha256.Sum256([]byte(data))), "split": map[string]any{"practice": practice, "exam": exam, "groups": values}}
}
