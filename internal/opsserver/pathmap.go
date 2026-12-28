package opsserver

import (
	"fmt"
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

func withinCleanPrefix(path, prefix string) bool {
	if prefix == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func translatePrefixChecked(val, from, to string) (mapped string, matched bool, escaped bool) {
	if !strings.HasPrefix(val, "/") {
		return val, false, false
	}
	rawMatches := withinCleanPrefix(val, from)
	cleaned := filepath.Clean(val)
	cleanMatches := withinCleanPrefix(cleaned, from)
	if rawMatches && !cleanMatches {
		return val, false, true
	}
	if !cleanMatches {
		return val, false, false
	}
	rest := strings.TrimPrefix(cleaned, from)
	var candidate string
	if to == "/" {
		if rest == "" {
			candidate = "/"
		} else {
			candidate = filepath.Clean(rest)
		}
	} else {
		candidate = filepath.Clean(to + rest)
	}
	if !withinCleanPrefix(candidate, to) {
		return val, false, true
	}
	return candidate, true, false
}

func translatePrefix(val, from, to string) (string, bool) {
	mapped, matched, escaped := translatePrefixChecked(val, from, to)
	if escaped || !matched {
		return val, false
	}
	return mapped, true
}

func mapArgsToHost(op string, args map[string]any, mappings []PathMapping) (map[string]any, error) {
	if len(mappings) == 0 || args == nil {
		return args, nil
	}
	ordered := slices.Clone(mappings)
	slices.SortFunc(ordered, func(a, b PathMapping) int {
		return len(b.ContainerPrefix) - len(a.ContainerPrefix)
	})
	var escapeErr error
	mapStr := func(s string) string {
		for _, m := range ordered {
			out, matched, escaped := translatePrefixChecked(s, m.ContainerPrefix, m.HostPrefix)
			if escaped {
				if escapeErr == nil {
					escapeErr = fmt.Errorf("path %q escapes container mount %s", s, m.ContainerPrefix)
				}
				return s
			}
			if matched {
				return out
			}
		}
		return s
	}
	out := make(map[string]any, len(args))
	for k, item := range args {
		// Preserve enter's command argv slice verbatim so container commands
		// execute against container mount paths rather than host paths.
		if op == "enter" && k == "command" {
			out[k] = item
			continue
		}
		out[k] = rewriteValue(item, mapStr)
	}
	if escapeErr != nil {
		return nil, escapeErr
	}
	return out, nil
}

func mapResultToContainer(op string, res map[string]any, mappings []PathMapping) map[string]any {
	if len(mappings) == 0 || res == nil {
		return res
	}
	ordered := slices.Clone(mappings)
	slices.SortFunc(ordered, func(a, b PathMapping) int {
		return len(b.HostPrefix) - len(a.HostPrefix)
	})
	mapStr := func(s string) string {
		for _, m := range ordered {
			if out, ok := translatePrefix(s, m.HostPrefix, m.ContainerPrefix); ok {
				return out
			}
		}
		return s
	}
	out := make(map[string]any, len(res))
	for k, item := range res {
		if op == "enter" && k == "command" {
			out[k] = item
			continue
		}
		out[k] = rewriteValue(item, mapStr)
	}
	return out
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
