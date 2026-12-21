package experiment

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits shared with view.py's version comparison helpers.
const (
	versionTextBytes    = 64 * 1024
	versionCompareChunk = 128 * 1024
	versionTreeEntries  = 4096
	versionDiffBytes    = 64000
)

var errVersionTextUnsupported = errors.New("binary or large version file")

func versionDiff(old, new string) (Object, error) {
	return versionDiffLimit(old, new, versionDiffBytes)
}

func versionDiffLimit(old, new string, limit int) (Object, error) {
	before, err := versionFiles(old)
	if err != nil {
		return nil, err
	}
	after, err := versionFiles(new)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(before)+len(after))
	for name := range before {
		names = append(names, name)
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	changes := []any{}
	for _, name := range names {
		a, b := before[name], after[name]
		regular := (a == nil || a.Mode().IsRegular()) && (b == nil || b.Mode().IsRegular())
		var patch string
		hasPatch, binaryOrLarge := false, false
		if regular {
			if a != nil && b != nil && a.Mode().Perm()&0o111 == b.Mode().Perm()&0o111 {
				equal, err := versionEqual(filepath.Join(old, name), filepath.Join(new, name))
				if err != nil {
					return nil, err
				}
				if equal {
					continue
				}
			}
			text, err := versionPatch(old, new, name, a != nil, b != nil)
			if errors.Is(err, errVersionTextUnsupported) {
				binaryOrLarge = true
			} else if err != nil {
				return nil, err
			} else {
				patch, hasPatch = text, true
			}
		}
		row, size := versionRow(name, a, b, patch, hasPatch, binaryOrLarge)
		if size > limit {
			return Object{"changes": changes, "truncated": true}, nil
		}
		limit -= size
		changes = append(changes, row)
	}
	return Object{"changes": changes, "truncated": false}, nil
}

// versionFiles mirrors view._version_files: inventory every entry without
// following links, counting directories as well, and reject oversized trees.
func versionFiles(root string) (map[string]os.FileInfo, error) {
	files := map[string]os.FileInfo{}
	todo := []string{root}
	count := 0
	for len(todo) > 0 {
		parent := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		entries, err := os.ReadDir(parent)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			count++
			if count > versionTreeEntries {
				return nil, errors.New("version directory has too many entries to compare")
			}
			child := filepath.Join(parent, entry.Name())
			info, err := os.Lstat(child)
			if err != nil {
				return nil, err
			}
			if info.IsDir() {
				todo = append(todo, child)
				continue
			}
			rel, err := filepath.Rel(root, child)
			if err != nil {
				return nil, err
			}
			files[rel] = info
		}
	}
	return files, nil
}

// versionEqual compares in bounded chunks, like view._version_equal.
func versionEqual(old, new string) (bool, error) {
	a, err := os.Open(old)
	if err != nil {
		return false, err
	}
	defer a.Close()
	b, err := os.Open(new)
	if err != nil {
		return false, err
	}
	defer b.Close()
	bufA := make([]byte, versionCompareChunk)
	bufB := make([]byte, versionCompareChunk)
	for {
		na, errA := io.ReadFull(a, bufA)
		if errA != nil && errA != io.EOF && errA != io.ErrUnexpectedEOF {
			return false, errA
		}
		nb, errB := io.ReadFull(b, bufB)
		if errB != nil && errB != io.EOF && errB != io.ErrUnexpectedEOF {
			return false, errB
		}
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		if errA != nil || errB != nil {
			return true, nil
		}
	}
}

// versionText matches view._version_text: at most 64 KiB, no NUL, strict UTF-8.
func versionText(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, versionTextBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > versionTextBytes || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return "", errVersionTextUnsupported
	}
	return string(raw), nil
}

func versionPatch(old, new, name string, hasOld, hasNew bool) (string, error) {
	left, right := "", ""
	if hasOld {
		text, err := versionText(filepath.Join(old, name))
		if err != nil {
			return "", err
		}
		left = text
	}
	if hasNew {
		text, err := versionText(filepath.Join(new, name))
		if err != nil {
			return "", err
		}
		right = text
	}
	return unifiedDiff(splitLines(left), splitLines(right), name), nil
}

// splitLines follows Python's str.splitlines() line boundaries.
func splitLines(s string) []string {
	lines := []string{}
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isLineBreak(r) {
			lines = append(lines, s[start:i])
			i += size
			if r == '\r' && i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

func isLineBreak(r rune) bool {
	switch r {
	case '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
		return true
	}
	return false
}

type diffMatch struct{ a, b, size int }

type diffOpcode struct {
	tag            string
	i1, i2, j1, j2 int
}

type lineMatcher struct {
	a, b        []string
	b2j         map[string][]int
	matched     []diffMatch
	haveMatched bool
	codes       []diffOpcode
	haveCodes   bool
}

func newLineMatcher(a, b []string) *lineMatcher {
	m := &lineMatcher{a: a, b: b, b2j: map[string][]int{}}
	for i, line := range b {
		m.b2j[line] = append(m.b2j[line], i)
	}
	// difflib's autojunk heuristic: popular lines are not candidates for a
	// longest match, but they can still be absorbed by the extension step.
	if n := len(b); n >= 200 {
		ntest := n/100 + 1
		var popular []string
		for line, indexes := range m.b2j {
			if len(indexes) > ntest {
				popular = append(popular, line)
			}
		}
		for _, line := range popular {
			delete(m.b2j, line)
		}
	}
	return m
}

func (m *lineMatcher) findLongestMatch(alo, ahi, blo, bhi int) diffMatch {
	besti, bestj, bestsize := alo, blo, 0
	j2len := map[int]int{}
	next := map[int]int{}
	for i := alo; i < ahi; i++ {
		clear(next)
		for _, j := range m.b2j[m.a[i]] {
			if j < blo {
				continue
			}
			if j >= bhi {
				break
			}
			k := j2len[j-1] + 1
			next[j] = k
			if k > bestsize {
				besti, bestj, bestsize = i-k+1, j-k+1, k
			}
		}
		j2len, next = next, j2len
	}
	// bjunk is empty because isjunk is nil; only popular lines were removed
	// from b2j, and difflib extends matches across those boundaries too.
	for besti > alo && bestj > blo && m.a[besti-1] == m.b[bestj-1] {
		besti--
		bestj--
		bestsize++
	}
	for besti+bestsize < ahi && bestj+bestsize < bhi && m.a[besti+bestsize] == m.b[bestj+bestsize] {
		bestsize++
	}
	return diffMatch{besti, bestj, bestsize}
}

func (m *lineMatcher) matchingBlocks() []diffMatch {
	if m.haveMatched {
		return m.matched
	}
	la, lb := len(m.a), len(m.b)
	queue := [][4]int{{0, la, 0, lb}}
	blocks := []diffMatch{}
	for len(queue) > 0 {
		q := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		alo, ahi, blo, bhi := q[0], q[1], q[2], q[3]
		x := m.findLongestMatch(alo, ahi, blo, bhi)
		if x.size > 0 {
			blocks = append(blocks, x)
			if alo < x.a && blo < x.b {
				queue = append(queue, [4]int{alo, x.a, blo, x.b})
			}
			if x.a+x.size < ahi && x.b+x.size < bhi {
				queue = append(queue, [4]int{x.a + x.size, ahi, x.b + x.size, bhi})
			}
		}
	}
	slices.SortFunc(blocks, func(x, y diffMatch) int {
		if x.a != y.a {
			if x.a < y.a {
				return -1
			}
			return 1
		}
		if x.b != y.b {
			if x.b < y.b {
				return -1
			}
			return 1
		}
		if x.size != y.size {
			if x.size < y.size {
				return -1
			}
			return 1
		}
		return 0
	})
	adjacent := []diffMatch{}
	i1, j1, k1 := 0, 0, 0
	for _, block := range blocks {
		i2, j2, k2 := block.a, block.b, block.size
		if i1+k1 == i2 && j1+k1 == j2 {
			k1 += k2
		} else {
			if k1 > 0 {
				adjacent = append(adjacent, diffMatch{i1, j1, k1})
			}
			i1, j1, k1 = i2, j2, k2
		}
	}
	if k1 > 0 {
		adjacent = append(adjacent, diffMatch{i1, j1, k1})
	}
	adjacent = append(adjacent, diffMatch{la, lb, 0})
	m.matched, m.haveMatched = adjacent, true
	return m.matched
}

func (m *lineMatcher) opcodes() []diffOpcode {
	if m.haveCodes {
		return m.codes
	}
	i, j := 0, 0
	out := []diffOpcode{}
	for _, block := range m.matchingBlocks() {
		ai, bj, size := block.a, block.b, block.size
		tag := ""
		if i < ai && j < bj {
			tag = "replace"
		} else if i < ai {
			tag = "delete"
		} else if j < bj {
			tag = "insert"
		}
		if tag != "" {
			out = append(out, diffOpcode{tag, i, ai, j, bj})
		}
		i, j = ai+size, bj+size
		if size > 0 {
			out = append(out, diffOpcode{"equal", ai, i, bj, j})
		}
	}
	m.codes, m.haveCodes = out, true
	return m.codes
}

func (m *lineMatcher) groupedOpcodes(n int) [][]diffOpcode {
	codes := slices.Clone(m.opcodes())
	if len(codes) == 0 {
		codes = []diffOpcode{{"equal", 0, 1, 0, 1}}
	}
	if codes[0].tag == "equal" {
		c := codes[0]
		codes[0] = diffOpcode{c.tag, max(c.i1, c.i2-n), c.i2, max(c.j1, c.j2-n), c.j2}
	}
	if last := len(codes) - 1; codes[last].tag == "equal" {
		c := codes[last]
		codes[last] = diffOpcode{c.tag, c.i1, min(c.i2, c.i1+n), c.j1, min(c.j2, c.j1+n)}
	}
	nn := n + n
	groups := [][]diffOpcode{}
	group := []diffOpcode{}
	for _, c := range codes {
		tag, i1, i2, j1, j2 := c.tag, c.i1, c.i2, c.j1, c.j2
		if tag == "equal" && i2-i1 > nn {
			group = append(group, diffOpcode{tag, i1, min(i2, i1+n), j1, min(j2, j1+n)})
			groups = append(groups, group)
			group = []diffOpcode{}
			i1, j1 = max(i1, i2-n), max(j1, j2-n)
		}
		group = append(group, diffOpcode{tag, i1, i2, j1, j2})
	}
	if len(group) > 0 && !(len(group) == 1 && group[0].tag == "equal") {
		groups = append(groups, group)
	}
	return groups
}

func formatRangeUnified(start, stop int) string {
	beginning := start + 1
	length := stop - start
	if length == 1 {
		return strconv.Itoa(beginning)
	}
	if length == 0 {
		beginning--
	}
	return fmt.Sprintf("%d,%d", beginning, length)
}

func unifiedDiff(a, b []string, name string) string {
	groups := newLineMatcher(a, b).groupedOpcodes(3)
	if len(groups) == 0 {
		return ""
	}
	var out strings.Builder
	wrote := false
	add := func(line string) {
		if wrote {
			out.WriteByte('\n')
		}
		wrote = true
		out.WriteString(line)
	}
	started := false
	for _, group := range groups {
		if !started {
			started = true
			add("--- " + name)
			add("+++ " + name)
		}
		first, last := group[0], group[len(group)-1]
		add("@@ -" + formatRangeUnified(first.i1, last.i2) + " +" + formatRangeUnified(first.j1, last.j2) + " @@")
		for _, op := range group {
			switch op.tag {
			case "equal":
				for _, line := range a[op.i1:op.i2] {
					add(" " + line)
				}
			case "replace":
				for _, line := range a[op.i1:op.i2] {
					add("-" + line)
				}
				for _, line := range b[op.j1:op.j2] {
					add("+" + line)
				}
			case "delete":
				for _, line := range a[op.i1:op.i2] {
					add("-" + line)
				}
			case "insert":
				for _, line := range b[op.j1:op.j2] {
					add("+" + line)
				}
			}
		}
	}
	return out.String()
}

// versionRow mirrors the insertion order and Python str(dict) byte size used by
// evidence.diff's limit accounting.
func versionRow(name string, before, after os.FileInfo, patch string, hasPatch, binaryOrLarge bool) (Object, int) {
	row := Object{"file": name}
	var repr strings.Builder
	repr.WriteString("{'file': ")
	writePythonString(&repr, name)
	repr.WriteString(", 'before': ")
	if before != nil {
		row["before"] = before.Size()
		repr.WriteString(strconv.FormatInt(before.Size(), 10))
	} else {
		row["before"] = nil
		repr.WriteString("None")
	}
	repr.WriteString(", 'after': ")
	if after != nil {
		row["after"] = after.Size()
		repr.WriteString(strconv.FormatInt(after.Size(), 10))
	} else {
		row["after"] = nil
		repr.WriteString("None")
	}
	if hasPatch {
		row["patch"] = patch
		repr.WriteString(", 'patch': ")
		writePythonString(&repr, patch)
	} else if binaryOrLarge {
		row["binary_or_large"] = true
		repr.WriteString(", 'binary_or_large': True")
	}
	repr.WriteString("}")
	return row, repr.Len()
}

// writePythonString writes the same representation as Python's str repr for
// valid UTF-8 text, so row size accounting matches len(str(row).encode()).
func writePythonString(b *strings.Builder, s string) {
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(quote):
			b.WriteByte('\\')
			b.WriteByte(quote)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case !unicode.IsPrint(r):
			if r < 0x100 {
				fmt.Fprintf(b, `\x%02x`, r)
			} else if r < 0x10000 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				fmt.Fprintf(b, `\U%08x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
}
