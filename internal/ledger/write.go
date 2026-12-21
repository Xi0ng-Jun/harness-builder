package ledger

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"harness-builder/internal/identity"
)

type Entry struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
}

func encode(h Head, entries []Entry) ([]byte, Head, error) {
	var lines []byte
	for _, item := range entries {
		v, err := identity.Decode(item.Data)
		if _, ok := v.(map[string]any); err != nil || !ok || item.Kind == "" {
			return nil, h, errors.New("expected ledger kind and data object")
		}
		data, err := identity.Canonical(v)
		if err != nil {
			return nil, h, err
		}
		event := Event{h.Count, time.Now().UTC().Format("2006-01-02T15:04:05-07:00"), item.Kind}
		rest := tail(event, h.Hash)
		start := len(lines)
		lines = append(lines, `{"data":`...)
		lines = append(lines, data...)
		hash := sha256.New()
		hash.Write(lines[start:])
		hash.Write(rest)
		h = Head{h.Count + 1, fmt.Sprintf("%x", hash.Sum(nil))}
		lines = fmt.Appendf(lines, `,"hash":%q`, h.Hash)
		lines = append(lines, rest...)
		lines = append(lines, '\n')
	}
	return lines, h, nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func publish(dir, name string, raw []byte) error {
	tmp, err := os.CreateTemp(dir, ".ledger-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDir(dir)
}

// Normal writes verify the immediately preceding record, not the entire
// history on every event. Approval checks and recovery verify the full chain.
func current(dir string, f *os.File, size int64) (Head, error) {
	h, err := readHead(dir)
	if size == 0 && errors.Is(err, os.ErrNotExist) {
		return Head{}, nil
	}
	if err != nil {
		return Head{}, err
	}
	invalid := errors.New("ledger tail does not match head")
	if size == 0 {
		return Head{}, invalid
	}
	end := size - 1
	buf := make([]byte, 32768)
	var newline [1]byte
	if _, err = f.ReadAt(newline[:], end); err != nil || newline[0] != '\n' {
		return Head{}, invalid
	}
	pos := end
	for pos > 0 {
		n := min(pos, int64(len(buf)))
		pos -= n
		if _, err = f.ReadAt(buf[:n], pos); err != nil {
			return Head{}, err
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			pos += int64(i + 1)
			break
		}
	}
	line := make([]byte, end-pos)
	if _, err = f.ReadAt(line, pos); err != nil {
		return Head{}, err
	}
	var link struct{ Prev string }
	if json.Unmarshal(line, &link) != nil || (pos == 0) != (h.Count == 1) || (h.Count == 1 && link.Prev != "") || (h.Count > 1 && len(link.Prev) != 64) {
		return Head{}, invalid
	}
	last, err := decode(line, Head{h.Count - 1, link.Prev})
	if err != nil || last.Hash != h.Hash {
		return Head{}, invalid
	}
	return h, nil
}

// The intended final head also detects a journal cut at a valid record boundary.
type transaction struct {
	Offset int64 `json:"offset"`
	Final  Head  `json:"final"`
}

func (tx transaction) prepare(dir string, lines []byte) error {
	header, err := json.Marshal(tx)
	if err != nil {
		return err
	}
	return publish(dir, journal, append(append(header, '\n'), lines...))
}

func (tx transaction) finish(dir string, f *os.File, missing []byte) error {
	if _, err := f.Write(missing); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := publish(dir, headName, tx.Final.bytes()); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, journal)); err != nil {
		return err
	}
	return syncDir(dir)
}

func Append(dir string, entries []Entry) ([]byte, error) {
	if len(entries) == 0 {
		return nil, errors.New("empty ledger batch")
	}
	guard, err := lock(dir, true)
	if err != nil {
		return nil, err
	}
	defer guard.Close()
	if err = clean(dir); err != nil {
		return nil, err
	}
	flags := os.O_RDWR | os.O_APPEND
	if _, err = os.Lstat(filepath.Join(dir, headName)); errors.Is(err, os.ErrNotExist) {
		flags |= os.O_CREATE
	}
	f, err := open(dir, logName, flags)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	before, err := current(dir, f, info.Size())
	if err != nil {
		return nil, err
	}
	lines, after, err := encode(before, entries)
	if err != nil {
		return nil, err
	}
	tx := transaction{info.Size(), after}
	if err = tx.prepare(dir, lines); err != nil {
		return nil, err
	}
	if err = tx.finish(dir, f, lines); err != nil {
		return nil, err
	}
	return lines, nil
}

// Preview reports the complete logical history without modifying either file.
// Recovery requires the same final hash that was reviewed before authorization.
func Pending(dir, expected string, visit func(Record) error) (Head, error) {
	apply := expected != ""
	guard, err := lock(dir, apply)
	if err != nil {
		return Head{}, err
	}
	defer guard.Close()
	j, err := open(dir, journal, os.O_RDONLY)
	if err != nil {
		return Head{}, err
	}
	defer j.Close()
	raw, err := io.ReadAll(j)
	if err != nil {
		return Head{}, err
	}
	header, lines, ok := bytes.Cut(raw, []byte{'\n'})
	var tx transaction
	invalid := errors.New("interrupted write does not match ledger; refusing recovery")
	if !ok || len(lines) == 0 || json.Unmarshal(header, &tx) != nil || tx.Offset < 0 {
		return Head{}, invalid
	}
	canonical, _ := json.Marshal(tx)
	if !bytes.Equal(header, canonical) || apply && tx.Final.Hash != expected {
		return Head{}, invalid
	}
	flags := os.O_RDONLY
	if apply {
		flags = os.O_RDWR | os.O_APPEND
	}
	f, err := open(dir, logName, flags)
	if err != nil {
		return Head{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Head{}, err
	}
	n := info.Size() - tx.Offset
	if n < 0 || n > int64(len(lines)) {
		return Head{}, invalid
	}
	before, err := scan(io.LimitReader(f, tx.Offset), Head{}, visit)
	if err != nil {
		return Head{}, err
	}
	after, err := scan(bytes.NewReader(lines), before, visit)
	if err != nil || after != tx.Final {
		return Head{}, invalid
	}
	h, err := readHead(dir)
	if errors.Is(err, os.ErrNotExist) && before.Count == 0 {
		h = Head{}
		err = nil
	}
	if err != nil || h != before && (h != after || n != int64(len(lines))) {
		return Head{}, invalid
	}
	suffix, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(suffix, lines[:n]) {
		return Head{}, invalid
	}
	if apply {
		err = tx.finish(dir, f, lines[n:])
	}
	return after, err
}
