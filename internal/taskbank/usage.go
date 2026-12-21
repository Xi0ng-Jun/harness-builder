package taskbank

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Record is the usage log inside the bank: one JSON line per (group, project).
const Record = "usage.jsonl"

// Use is one usage line, in the field order the reference writes.
type Use struct {
	Group       string `json:"group"`
	Project     string `json:"project"`
	ProjectPath string `json:"project_path"`
	Time        string `json:"time"`
}

// GroupUse is one listed exam group.
type GroupUse struct {
	ID    string `json:"id"`
	Tasks int    `json:"tasks"`
	Uses  int    `json:"uses"`
}

// Listing is the result of ListGroups.
type Listing struct {
	Groups []GroupUse `json:"groups"`
}

func openLog(bank string, flag int, lock int) (*os.File, error) {
	path := filepath.Join(bank, Record)
	f, err := os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil && (!st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1) {
		err = fmt.Errorf("%s: expected an unlinked regular file", path)
	}
	if err == nil {
		err = syscall.Flock(int(f.Fd()), lock)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func parseUses(path string, raw []byte) ([]Use, error) {
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		return nil, fmt.Errorf("%s: ends with a partial line; restore it before continuing", path)
	}
	var uses []Use
	for n, line := range bytes.Split(raw, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var fields map[string]any
		dec := json.NewDecoder(bytes.NewReader(line))
		bad := fmt.Errorf("%s line %d: expected a JSON object with text group, project, project_path and time", path, n+1)
		if dec.Decode(&fields) != nil || dec.More() || len(fields) != 4 {
			return nil, bad
		}
		var row [4]string
		for i, key := range []string{"group", "project", "project_path", "time"} {
			s, ok := fields[key].(string)
			if !ok || s == "" {
				return nil, bad
			}
			row[i] = s
		}
		uses = append(uses, Use{row[0], row[1], row[2], row[3]})
	}
	return uses, nil
}

// ReadUses reads the usage log under a shared lock; a missing log is empty.
func ReadUses(bank string) ([]Use, error) {
	f, err := openLog(bank, os.O_RDONLY, syscall.LOCK_SH)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return parseUses(f.Name(), raw)
}

// RecordUse counts a project once for its exam group, however often it is
// called. Concurrent writers are serialized with flock and append whole lines.
// It reports whether a new line was written.
func RecordUse(bank, group, project, projectPath string, now time.Time) (bool, error) {
	if _, ok := BankGroups[group]; !ok {
		return false, errors.New("tasks.exam_group: unknown built-in exam group; see hb-host tasks list")
	}
	if project == "" || !filepath.IsAbs(projectPath) {
		return false, errors.New("record a named project by its absolute path")
	}
	f, err := openLog(bank, os.O_RDWR|os.O_CREATE|os.O_APPEND, syscall.LOCK_EX)
	if err != nil {
		return false, err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return false, err
	}
	uses, err := parseUses(f.Name(), raw)
	if err != nil {
		return false, err
	}
	for _, u := range uses {
		if u.Group == group && u.ProjectPath == projectPath {
			return false, nil
		}
	}
	line := pyLine(Use{group, project, projectPath, isoTime(now)})
	if _, err = f.Write([]byte(line)); err != nil {
		return false, err
	}
	return true, f.Sync()
}

// ListGroups lists the released exam groups, their size and how many
// projects used each. It reads no task trees.
func ListGroups(catalog fs.FS, bank string) (Listing, error) {
	uses, err := ReadUses(bank)
	if err != nil {
		return Listing{}, err
	}
	out := Listing{Groups: []GroupUse{}}
	for _, id := range bankOrder {
		_, members, _, err := BankGroup(catalog, id)
		if err != nil {
			return Listing{}, err
		}
		count := 0
		for _, u := range uses {
			if u.Group == id {
				count++
			}
		}
		out.Groups = append(out.Groups, GroupUse{id, len(members), count})
	}
	return out, nil
}

// isoTime matches Python's datetime.now(timezone.utc).isoformat().
func isoTime(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond()/1000 == 0 {
		return t.Format("2006-01-02T15:04:05+00:00")
	}
	return t.Format("2006-01-02T15:04:05.000000+00:00")
}

// pyLine matches json.dumps(row) + "\n" with Python's default separators and
// ASCII escaping, so logs written by either implementation look the same.
func pyLine(u Use) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, kv := range [][2]string{{"group", u.Group}, {"project", u.Project}, {"project_path", u.ProjectPath}, {"time", u.Time}} {
		if i > 0 {
			b.WriteString(", ")
		}
		pyString(&b, kv[0])
		b.WriteString(": ")
		pyString(&b, kv[1])
	}
	b.WriteString("}\n")
	return b.String()
}

func pyString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r >= 0x20 && r <= 0x7e:
				b.WriteRune(r)
			case r > 0xffff:
				r -= 0x10000
				fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			default:
				fmt.Fprintf(b, `\u%04x`, r)
			}
		}
	}
	b.WriteByte('"')
}
