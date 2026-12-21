// Package identity reproduces the canonical plan and directory encodings used
// by evaluation.py and harness_repo.py. Their whitespace and Unicode rules differ.
package identity

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
)

func quote(dst []byte, s string, ascii bool) []byte {
	dst = append(dst, '"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			dst = append(dst, '\\', byte(r))
		case '\b':
			dst = append(dst, `\b`...)
		case '\f':
			dst = append(dst, `\f`...)
		case '\n':
			dst = append(dst, `\n`...)
		case '\r':
			dst = append(dst, `\r`...)
		case '\t':
			dst = append(dst, `\t`...)
		default:
			if r < 32 || ascii && r >= 127 {
				if r > 0xffff {
					hi, lo := utf16.EncodeRune(r)
					dst = fmt.Appendf(dst, `\u%04x\u%04x`, hi, lo)
				} else {
					dst = fmt.Appendf(dst, `\u%04x`, r)
				}
			} else {
				dst = utf8.AppendRune(dst, r)
			}
		}
	}
	return append(dst, '"')
}

// Keep integer tokens exact, including values beyond float64 precision. Float
// inputs are serialized with Python's repr thresholds and integral .0 suffix.
func appendNumber(dst []byte, n json.Number) ([]byte, error) {
	if !strings.ContainsAny(n.String(), ".eE") {
		if n == "-0" {
			n = "0"
		}
		return append(dst, n.String()...), nil
	}
	f, err := n.Float64()
	if err != nil {
		return nil, errors.New("non-finite plan number")
	}
	exp := strconv.FormatFloat(f, 'e', -1, 64)
	power, _ := strconv.Atoi(exp[strings.IndexByte(exp, 'e')+1:])
	if power < -4 || power >= 16 {
		return append(dst, exp...), nil
	}
	fixed := strconv.FormatFloat(f, 'f', -1, 64)
	dst = append(dst, fixed...)
	if !strings.Contains(fixed, ".") {
		dst = append(dst, '.', '0')
	}
	return dst, nil
}

func canonical(dst []byte, v any) ([]byte, error) {
	var err error
	switch x := v.(type) {
	case nil:
		return append(dst, "null"...), nil
	case bool:
		return strconv.AppendBool(dst, x), nil
	case int:
		return strconv.AppendInt(dst, int64(x), 10), nil
	case []string:
		a := make([]any, len(x))
		for i, v := range x {
			a[i] = v
		}
		return canonical(dst, a)
	case string:
		return quote(dst, x, false), nil
	case json.Number:
		return appendNumber(dst, x)
	case int64:
		return strconv.AppendInt(dst, x, 10), nil
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			return nil, errors.New("non-finite plan number")
		}
		return appendNumber(dst, json.Number(strconv.FormatFloat(x, 'e', -1, 64)))
	case []any:
		dst = append(dst, '[')
		for i, item := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = canonical(dst, item)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	case map[string]any:
		dst = append(dst, '{')
		for i, k := range slices.Sorted(maps.Keys(x)) {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(quote(dst, k, false), ':')
			dst, err = canonical(dst, x[k])
			if err != nil {
				return nil, err
			}
		}
		return append(dst, '}'), nil
	default:
		return nil, fmt.Errorf("not a decoded JSON value: %T", v)
	}
}

// Canonical serializes a decoded JSON value using the persisted Python format.
func Canonical(v any) ([]byte, error) { return canonical(nil, v) }

func Digest(v any) (string, error) {
	b, err := Canonical(v)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

// Decode without accepting duplicate keys or rounding numbers during parsing.
func Decode(raw []byte) (any, error) {
	if !json.Valid(raw) || !utf8.Valid(raw) {
		return nil, errors.New("expected a single UTF-8 JSON value")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return value(d)
}

func value(d *json.Decoder) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		obj := map[string]any{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, err
			}
			k := key.(string)
			if _, ok := obj[k]; ok {
				return nil, errors.New("duplicate JSON key")
			}
			obj[k], err = value(d)
			if err != nil {
				return nil, err
			}
		}
		_, err = d.Token()
		return obj, err
	case json.Delim('['):
		list := []any{}
		for d.More() {
			item, err := value(d)
			if err != nil {
				return nil, err
			}
			list = append(list, item)
		}
		_, err = d.Token()
		return list, err
	}
	return token, nil
}

func fileDigest(path string, info os.FileInfo, buf []byte) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, current) || !current.Mode().IsRegular() {
		return "", errors.New("file changed while hashing")
	}
	h := sha256.New()
	if _, err = io.CopyBuffer(h, struct{ io.Reader }{f}, buf); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// File hashes a regular source without following a substituted link or opening
// a blocking special file. Project previews retain this digest until staging.
func File(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a regular file")
	}
	return fileDigest(path, info, make([]byte, 32*1024))
}

// FileEntry represents a projected regular file. Directories are implicit.
type FileEntry struct {
	Digest     string
	Executable bool
}

func ProjectedTree(files map[string]FileEntry) (string, error) {
	return ProjectedLayout(files, nil)
}

// Include explicit directories for program bundles that rely on empty folders.
func ProjectedLayout(files map[string]FileEntry, dirs []string) (string, error) {
	entries := map[string]FileEntry{}
	for _, dir := range dirs {
		if !filepath.IsLocal(dir) || filepath.Clean(dir) != dir || dir == "." || !utf8.ValidString(dir) {
			return "", errors.New("invalid projected directory")
		}
		for d := dir; d != "."; d = filepath.Dir(d) {
			if _, conflict := files[d]; conflict {
				return "", errors.New("projected directory overlaps file")
			}
			entries[d] = FileEntry{}
		}
	}
	for path, f := range files {
		if !filepath.IsLocal(path) || filepath.Clean(path) != path || path == "." || !utf8.ValidString(path) || len(f.Digest) != 64 {
			return "", errors.New("invalid projected file")
		}
		entries[path] = f
		for parent := filepath.Dir(path); parent != "."; parent = filepath.Dir(parent) {
			if _, conflict := files[parent]; conflict {
				return "", errors.New("projected file overlaps directory")
			}
			entries[parent] = FileEntry{}
		}
	}
	paths := slices.Collect(maps.Keys(entries))
	slices.SortFunc(paths, func(a, b string) int { return slices.Compare(strings.Split(a, "/"), strings.Split(b, "/")) })
	h := sha256.New()
	for _, path := range paths {
		name := quote(nil, path, true)
		f := entries[path]
		if f.Digest == "" {
			fmt.Fprintf(h, "[\"d\", %s]\n", name)
		} else {
			fmt.Fprintf(h, "[\"f\", %s, %t, \"%s\"]\n", name, f.Executable, f.Digest)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func Tree(root string) (string, error) {
	return hashTree(root, false)
}

// Archive receipts cover every byte, including normally ignored caches.
func ArchiveTree(root string) (string, error) {
	if real, err := filepath.EvalSymlinks(root); err != nil || real != root {
		return "", errors.New("missing or linked archive directory")
	}
	return hashTree(root, true)
}

func hashTree(root string, archive bool) (string, error) {
	h := sha256.New()
	buf := make([]byte, 128*1024)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			if !entry.IsDir() {
				return errors.New("expected a real snapshot directory")
			}
			return nil
		}
		if !archive && entry.Name() == "__pycache__" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !utf8.ValidString(rel) {
			return errors.New("non-UTF-8 snapshot path")
		}
		name := quote(nil, rel, true)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			fmt.Fprintf(h, "[\"d\", %s]\n", name)
		case info.Mode()&os.ModeSymlink != 0:
			if archive {
				return errors.New("link in baseline archive")
			}
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if !utf8.ValidString(target) {
				return errors.New("non-UTF-8 link target")
			}
			fmt.Fprintf(h, "[\"l\", %s, %s]\n", name, quote(nil, target, true))
		case info.Mode().IsRegular():
			if archive && info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return errors.New("linked baseline file")
			}
			sum, err := fileDigest(path, info, buf)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "[\"f\", %s, %t, \"%s\"]\n", name, info.Mode()&0111 != 0, sum)
		default:
			return errors.New("unsupported file in snapshot")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
