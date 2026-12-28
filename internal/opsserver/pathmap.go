package opsserver

import (
	"path/filepath"
	"slices"
	"strings"
)

// PathMapping translates paths between host directories and container mount
// targets on an isolated Developer HB_OPS channel.
type PathMapping struct {
	HostPrefix      string
	ContainerPrefix string
}

// WithPathMappings translates container paths in incoming request args to host
// paths and rewrites host paths in outgoing Reply.Result payloads to container
// paths (longest prefix first).
func WithPathMappings(mappings ...PathMapping) Option {
	var clean []PathMapping
	for _, m := range mappings {
		hp := filepath.Clean(strings.TrimSpace(m.HostPrefix))
		cp := filepath.Clean(strings.TrimSpace(m.ContainerPrefix))
		if hp == "" || hp == "." || cp == "" || cp == "." {
			continue
		}
		clean = append(clean, PathMapping{HostPrefix: hp, ContainerPrefix: cp})
	}
	return func(o *options) {
		o.pathMappings = append(o.pathMappings, clean...)
	}
}

func translatePrefix(val, from, to string) (string, bool) {
	if val == from {
		return to, true
	}
	prefix := from + "/"
	if from == "/" {
		prefix = "/"
	}
	if strings.HasPrefix(val, prefix) {
		rest := strings.TrimPrefix(val, from)
		if to == "/" {
			return rest, true
		}
		return to + rest, true
	}
	return val, false
}

func mapArgsToHost(v any, mappings []PathMapping) any {
	if len(mappings) == 0 {
		return v
	}
	ordered := slices.Clone(mappings)
	slices.SortFunc(ordered, func(a, b PathMapping) int {
		return len(b.ContainerPrefix) - len(a.ContainerPrefix)
	})
	return rewriteValue(v, func(s string) string {
		for _, m := range ordered {
			if out, ok := translatePrefix(s, m.ContainerPrefix, m.HostPrefix); ok {
				return out
			}
		}
		return s
	})
}

func mapResultToContainer(v any, mappings []PathMapping) any {
	if len(mappings) == 0 {
		return v
	}
	ordered := slices.Clone(mappings)
	slices.SortFunc(ordered, func(a, b PathMapping) int {
		return len(b.HostPrefix) - len(a.HostPrefix)
	})
	return rewriteValue(v, func(s string) string {
		for _, m := range ordered {
			if out, ok := translatePrefix(s, m.HostPrefix, m.ContainerPrefix); ok {
				return out
			}
		}
		return s
	})
}

func rewriteValue(v any, fn func(string) string) any {
	switch x := v.(type) {
	case string:
		return fn(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = rewriteValue(item, fn)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, item := range x {
			out[i] = fn(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = rewriteValue(item, fn)
		}
		return out
	default:
		return v
	}
}
