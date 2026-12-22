package project

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"harness-builder/internal/identity"
)

type Table struct {
	Input    string `json:"input"`
	Label    string `json:"label"`
	ID       string `json:"id"`
	Split    string `json:"split"`
	Practice string `json:"practice"`
	Exam     string `json:"exam"`
	PerCase  bool   `json:"per_case"`
	Reserved string `json:"reserved,omitempty"`
}

type tableRow struct{ input, label string }
type projection struct {
	practice, exam []string
	rows           map[string]tableRow
}

func answerName(name string) bool {
	name = strings.ToLower(name)
	return slices.Contains(labels, name) || slices.Contains([]string{"label", "answer", "reference", "target"}, name)
}

func reservedName(name string) bool {
	return slices.Contains([]string{"reserved", "holdout", "exam", "test", "eval", "blind"}, strings.ToLower(name))
}

func (t Table) validate(source string) error {
	if !t.PerCase {
		return errors.New("METRIC_SCOPE_REQUIRED: only use --per-case for independently graded rows. Preserve batch metrics in a dedicated adapter.")
	}
	if answerName(t.Input) || answerName(t.ID) {
		return errors.New("Do not map an answer field to public input or case ID.")
	}
	if reservedName(t.Practice) || t.Reserved != "" && reservedName(stem(filepath.Base(source))) {
		return errors.New("SPLIT_REQUIRED: do not map a reserved split to practice.")
	}
	for _, k := range []string{t.Input, t.Label, t.ID, t.Split, t.Practice, t.Exam} {
		if strings.TrimSpace(k) == "" {
			return errors.New("expected nonempty table columns and split names")
		}
	}
	keys := []string{t.Input, t.Label, t.ID}
	if t.Reserved == "" {
		keys = append(keys, t.Split)
	}
	slices.Sort(keys)
	if len(slices.Compact(keys)) != len(keys) || t.Practice == t.Exam {
		return errors.New("Use distinct columns and split names.")
	}
	return nil
}

func (t Table) read(root, source string, remoteExam bool) (*projection, error) {
	if err := t.validate(source); err != nil {
		return nil, err
	}
	data := &projection{practice: []string{}, exam: []string{}, rows: map[string]tableRow{}}
	paths := []string{source}
	if t.Reserved != "" {
		paths = append(paths, t.Reserved)
	}
	for i, name := range paths {
		path, err := safePath(root, name, false, true)
		if err != nil {
			return nil, err
		}
		err = eachRow(path, func(n int, row Object) error {
			var key string
			switch x := row[t.ID].(type) {
			case string:
				key = x
			case json.Number:
				if !strings.ContainsAny(x.String(), ".eE") {
					key = x.String()
					if key == "-0" {
						key = "0"
					}
				}
			}
			id, err := caseID(key)
			if err != nil {
				return err
			}
			if _, ok := data.rows[id]; ok {
				return fmt.Errorf("Duplicate row ID: %s.", id)
			}
			practice := i == 0
			if len(paths) == 1 {
				side := cellText(row[t.Split])
				if b, ok := row[t.Split].(bool); ok {
					if b {
						side = "True"
					} else {
						side = "False"
					}
				}
				if side != t.Practice && side != t.Exam {
					return fmt.Errorf("SPLIT_REQUIRED: row %d has an unassigned split. Do not drop or guess groups.", n)
				}
				practice = side == t.Practice
			}
			input, label := cellText(row[t.Input]), cellText(row[t.Label])
			if strings.TrimSpace(input) == "" || strings.TrimSpace(label) == "" {
				return fmt.Errorf("Missing input or label in row %d.", n)
			}
			if practice {
				data.practice = append(data.practice, id)
			} else {
				data.exam = append(data.exam, id)
			}
			// encoding/csv shares one string for the entire record. Don't retain
			// unrelated cells (including private metadata) via substrings.
			data.rows[id] = tableRow{strings.Clone(input), strings.Clone(label)}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if remoteExam {
		if len(data.exam) > 0 {
			return nil, errors.New("EXAM_EXPOSED: reserved rows must not be present in the development project")
		}
		if len(data.practice) == 0 {
			return nil, errors.New("SPLIT_REQUIRED: supply at least one practice row.")
		}
		return data, nil
	}
	if len(data.practice) == 0 || len(data.exam) == 0 && len(data.practice) != 1 {
		return nil, errors.New("SPLIT_REQUIRED: supply both groups, or one public trial row.")
	}
	return data, nil
}

var invalidTable = errors.New("Invalid table; check encoding, row syntax and unique field names.")

func eachRow(path string, visit func(int, Object) error) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	r := bufio.NewReader(file)
	var offset int64
	if prefix, _ := r.Peek(3); bytes.Equal(prefix, []byte{0xef, 0xbb, 0xbf}) {
		r.Discard(3)
		offset = 3
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".csv":
		reader := csv.NewReader(r)
		reader.FieldsPerRecord = -1
		header, err := csvRecord(file, reader, offset)
		if err != nil {
			return invalidTable
		}
		seen := map[string]bool{}
		for _, field := range header {
			if seen[field] || !utf8.ValidString(field) {
				return invalidTable
			}
			seen[field] = true
		}
		reader.ReuseRecord = true
		for n := 1; ; n++ {
			record, err := csvRecord(file, reader, offset)
			if err == io.EOF {
				return nil
			}
			if err != nil || len(record) > len(header) {
				return invalidTable
			}
			row := make(Object, len(header))
			for j, value := range record {
				if !utf8.ValidString(value) {
					return invalidTable
				}
				row[header[j]] = value
			}
			if err = visit(n, row); err != nil {
				return err
			}
		}
	case ".jsonl":
		for n := 1; ; n++ {
			line, err := r.ReadBytes('\n')
			if err == io.EOF && len(line) == 0 {
				return nil
			}
			if err != nil && err != io.EOF {
				return err
			}
			row, err := jsonRow(line)
			if err != nil {
				return invalidTable
			}
			if err = visit(n, row); err != nil {
				return err
			}
		}
	default:
		return errors.New("Choose a UTF-8 CSV or JSONL file.")
	}
}

// encoding/csv normalizes embedded CRLF to LF. Only revisit multiline
// records, whose exact line endings affect the input and exposure digests.
func csvRecord(file *os.File, reader *csv.Reader, offset int64) ([]string, error) {
	start := reader.InputOffset()
	row, err := reader.Read()
	if err != nil || !slices.ContainsFunc(row, func(s string) bool { return strings.Contains(s, "\n") }) {
		return row, err
	}
	raw := make([]byte, reader.InputOffset()-start)
	if _, err = file.ReadAt(raw, offset+start); err != nil {
		return nil, err
	}
	for bytes.HasPrefix(raw, []byte("\n")) || bytes.HasPrefix(raw, []byte("\r\n")) {
		raw = raw[bytes.IndexByte(raw, '\n')+1:]
	}
	for i, field := range row {
		if !strings.Contains(field, "\n") {
			continue
		}
		var b strings.Builder
		for {
			part, rest, ok := strings.Cut(field, "\n")
			b.WriteString(part)
			if !ok {
				break
			}
			j := bytes.IndexByte(raw, '\n')
			if j < 0 {
				return nil, invalidTable
			}
			if j > 0 && raw[j-1] == '\r' {
				b.WriteByte('\r')
			}
			b.WriteByte('\n')
			field, raw = rest, raw[j+1:]
		}
		row[i] = b.String()
	}
	return row, nil
}

func cellText(x any) string {
	if x == nil {
		return ""
	}
	if text, ok := x.(string); ok {
		return text
	}
	if raw, ok := x.(json.RawMessage); ok {
		return string(raw)
	}
	b, err := identity.Canonical(x)
	if err != nil {
		return ""
	}
	return string(b)
}

// Structured cells are solver inputs, not canonical plan maps. Preserve key
// order, spaces, Unicode and numeric spelling as in json.dumps(ensure_ascii=False).
func jsonRow(line []byte) (Object, error) {
	if !utf8.Valid(line) || !json.Valid(line) {
		return nil, invalidTable
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return nil, invalidTable
	}
	row := Object{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, err
		}
		name := key.(string)
		if _, dup := row[name]; dup {
			return nil, invalidTable
		}
		value, err := d.Token()
		if err != nil {
			return nil, err
		}
		if start, ok := value.(json.Delim); ok {
			raw, err := jsonContainer(d, nil, start)
			if err != nil {
				return nil, err
			}
			value = json.RawMessage(raw)
		}
		row[name] = value
	}
	return row, nil
}

func jsonContainer(d *json.Decoder, dst []byte, start json.Delim) ([]byte, error) {
	dst = append(dst, byte(start))
	seen := map[string]bool{}
	for i := 0; d.More(); i++ {
		if i > 0 {
			dst = append(dst, ',', ' ')
		}
		if start == '{' {
			key, err := d.Token()
			if err != nil || seen[key.(string)] {
				return nil, invalidTable
			}
			seen[key.(string)] = true
			quoted, _ := identity.Canonical(key)
			dst = append(dst, quoted...)
			dst = append(dst, ':', ' ')
		}
		value, err := d.Token()
		if err != nil {
			return nil, err
		}
		if nested, ok := value.(json.Delim); ok {
			dst, err = jsonContainer(d, dst, nested)
		} else {
			var raw []byte
			raw, err = identity.Canonical(value)
			dst = append(dst, raw...)
		}
		if err != nil {
			return nil, err
		}
	}
	end, err := d.Token()
	if err != nil {
		return nil, err
	}
	return append(dst, byte(end.(json.Delim))), nil
}
