package products

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// environ is a process environment with Python os.environ semantics for the
// launchers: the first entry of a name wins, entries without '=' are ignored,
// and the result is listed in sorted order so plans are deterministic.
type environ map[string]string

func newEnviron(env []string) environ {
	e := environ{}
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if _, seen := e[k]; !seen {
			e[k] = v
		}
	}
	return e
}

func (e environ) require(keys ...string) error {
	for _, k := range keys {
		if _, ok := e[k]; !ok {
			return fmt.Errorf("missing %s", k)
		}
	}
	return nil
}

func (e environ) dropPrefixes(prefixes ...string) {
	for k := range e {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				delete(e, k)
				break
			}
		}
	}
}

func (e environ) list() []string {
	out := make([]string, 0, len(e))
	for k, v := range e {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

func (e environ) clone() environ {
	out := make(environ, len(e))
	for k, v := range e {
		out[k] = v
	}
	return out
}

// kv is one member of a JSON object whose member order matters.
type kv struct {
	key   string
	value any
}

// pyDumps renders strings, bools, nil, []any and []kv exactly like Python's
// json.dumps with default options (ensure_ascii, ", " and ": " separators).
func pyDumps(v any) string {
	var b strings.Builder
	pyWrite(&b, v)
	return b.String()
}

func pyWrite(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		pyString(b, x)
	case []any:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			pyWrite(b, item)
		}
		b.WriteByte(']')
	case []kv:
		b.WriteByte('{')
		for i, m := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			pyString(b, m.key)
			b.WriteString(": ")
			pyWrite(b, m.value)
		}
		b.WriteByte('}')
	default:
		pyString(b, fmt.Sprint(x))
	}
}

func pyString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || (r > 0x7e && r < 0x10000):
			if r == 0x7f {
				b.WriteRune(r)
				continue
			}
			fmt.Fprintf(b, `\u%04x`, r)
		case r >= 0x10000:
			r -= 0x10000
			fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}
