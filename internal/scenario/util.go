package scenario

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

var taskID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
var settingName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ScenarioError reports a scenario directory that does not meet the interface.
type ScenarioError struct{ Message string }

func (e *ScenarioError) Error() string { return e.Message }

func fail(format string, args ...any) error {
	return &ScenarioError{Message: fmt.Sprintf(format, args...)}
}

func absolutePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return abs
}

// resolvePath reproduces pathlib.Path.resolve(strict=False): symlinks in any
// existing prefix are resolved, while a missing tail is only made absolute.
func resolvePath(path string) string {
	abs := absolutePath(path)
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	var tail []string
	current := abs
	for {
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		tail = append(tail, filepath.Base(current))
		current = parent
		if real, err := filepath.EvalSymlinks(current); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real
		}
	}
	return abs
}

// resolveRelative joins rel to base unless rel is already absolute, like pathlib's "/".
func resolveRelative(base, rel string) string {
	if filepath.IsAbs(rel) {
		return resolvePath(rel)
	}
	return resolvePath(filepath.Join(base, rel))
}

// isAncestor reports whether parent is a strict directory ancestor of child.
func isAncestor(parent, child string) bool {
	if parent == child {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func mkdir(path string) (string, error) {
	abs := absolutePath(path)
	if err := os.MkdirAll(abs, 0777); err != nil {
		return "", err
	}
	return abs, nil
}

func existingDir(path string) (string, error) {
	abs := absolutePath(path)
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", fail("%s: not a directory", abs)
	}
	return abs, nil
}

func pyQuote(text string) string {
	quote := byte('\'')
	if strings.ContainsRune(text, '\'') && !strings.ContainsRune(text, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range text {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r == rune(quote) {
				b.WriteByte('\\')
				b.WriteRune(r)
			} else if r < 32 || r == 127 {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte(quote)
	return b.String()
}

func pyList(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyQuote(item))
	}
	b.WriteByte(']')
	return b.String()
}

func pyRepr(value any) string {
	switch v := value.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return pyQuote(v)
	case json.Number:
		return v.String()
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = pyRepr(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := sortedKeys(v)
		parts := make([]string, len(keys))
		for i, key := range keys {
			parts[i] = pyQuote(key) + ": " + pyRepr(v[key])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		return fmt.Sprint(v)
	}
}

func mapsKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func sortedKeys(m map[string]any) []string {
	keys := mapsKeys(m)
	slices.Sort(keys)
	return keys
}

func jsonNumber(value any) (float64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := number.Float64()
	if err != nil {
		return 0, false
	}
	return f, true
}

func positiveNumber(value any) (float64, bool) {
	f, ok := jsonNumber(value)
	return f, ok && f > 0
}

func integerToken(value any) (string, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return "", false
	}
	text := number.String()
	if strings.ContainsAny(text, ".eE") {
		return "", false
	}
	return text, true
}

func positiveInt(value any) (int, bool) {
	text, ok := integerToken(value)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n <= 0 || int64(int(n)) != n {
		return 0, false
	}
	return int(n), true
}

func nonNegativeInt(value any) (int, bool) {
	text, ok := integerToken(value)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 || int64(int(n)) != n {
		return 0, false
	}
	return int(n), true
}

func anyInt(value any) (int, bool) {
	text, ok := integerToken(value)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || int64(int(n)) != n {
		return 0, false
	}
	return int(n), true
}

// pythonFloat formats a finite float like Python's repr(float).
func pythonFloat(f float64) string {
	exp := strconv.FormatFloat(f, 'e', -1, 64)
	power, _ := strconv.Atoi(exp[strings.IndexByte(exp, 'e')+1:])
	if power < -4 || power >= 16 {
		return exp
	}
	fixed := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(fixed, ".") {
		fixed += ".0"
	}
	return fixed
}

func executableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && syscall.Access(path, 1) == nil
}

func roundSeconds(seconds float64) float64 {
	return math.RoundToEven(seconds*1000) / 1000
}
