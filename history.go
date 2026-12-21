package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"
)

const experimentsDir = ".hb/experiments"

var experimentID = regexp.MustCompile(`^[0-9]{6}$`)

type experimentRow struct {
	ID       string `json:"id"`
	Stage    string `json:"stage"`
	Deadline string `json:"deadline"`
}

type event struct {
	Seq  int    `json:"seq"`
	Time string `json:"time"`
	Kind string `json:"kind"`
}

type history struct {
	Events    []event
	Count     int
	deadline  int64
	delivered bool
}

func directories(paths ...string) error {
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("expected a real directory: %s", path)
		}
	}
	return nil
}

func regular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("expected a regular file: %s", path)
	}
	return f, nil
}

func running(state string) (bool, error) {
	for _, name := range []string{"go.lock", "busy.lock"} {
		f, err := regular(filepath.Join(state, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// The writer only appends. Capture the committed length and head together,
// then release its lock before reading potentially large experiment histories.
func snapshot(dir string, file *os.File) (io.Reader, []byte, error) {
	lock, err := regular(dir + "/lock")
	if err != nil {
		return nil, nil, err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_SH); err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	head, err := regular(dir + "/head.json")
	if err != nil {
		return nil, nil, err
	}
	defer head.Close()
	raw, err := io.ReadAll(io.LimitReader(head, 1025))
	return io.LimitReader(file, info.Size()), raw, err
}

type record struct {
	event
	Data json.RawMessage `json:"data"`
	Hash string          `json:"hash"`
	Prev string          `json:"prev"`
}

// ledger.py writes sorted, compact UTF-8 JSON. Preserve nested data bytes
// verbatim (including Python float notation), removing only the outer hash.
func decodeRecord(line []byte, seq int, prev string) (record, error) {
	var r record
	invalid := fmt.Errorf("ledger entry %d failed verification", seq)
	if json.Unmarshal(line, &r) != nil || r.Seq != seq || r.Prev != prev || len(r.Hash) != 64 || len(r.Data) == 0 || r.Data[0] != '{' || r.Kind == "" || r.Time == "" {
		return r, invalid
	}
	prefix := []byte(`{"data":`)
	start := len(prefix) + len(r.Data)
	tail := fmt.Appendf(nil, `,"kind":%q,"prev":%q,"seq":%d,"time":%q}`, r.Kind, prev, seq, r.Time)
	field := `,"hash":"` + r.Hash + `"`
	if len(line) != start+len(field)+len(tail) || !bytes.HasPrefix(line, prefix) || !bytes.Equal(line[len(prefix):start], r.Data) || string(line[start:start+len(field)]) != field || !bytes.HasSuffix(line, tail) {
		return r, invalid
	}
	h := sha256.New()
	h.Write(line[:start])
	h.Write(tail)
	if hex.EncodeToString(h.Sum(nil)) != r.Hash {
		return r, invalid
	}
	return r, nil
}

var noLedger = errors.New("no experiment ledger")

func readHistory(id string, from, limit int) (history, error) {
	result := history{Events: []event{}}
	if !experimentID.MatchString(id) {
		return result, errors.New("expected a six-digit experiment ID")
	}
	base := filepath.Join(experimentsDir, id)
	dir := base + "/state/ledger"
	if err := directories(".hb", experimentsDir, base, base+"/state", dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, noLedger
		}
		return result, err
	}
	f, err := regular(dir + "/ledger.jsonl")
	if errors.Is(err, os.ErrNotExist) {
		return result, noLedger
	}
	if err != nil {
		return result, err
	}
	defer f.Close()
	input, head, err := snapshot(dir, f)
	if err != nil {
		return result, err
	}
	stream := bufio.NewReader(input)
	prev := ""
	for {
		line, err := stream.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil {
			return result, fmt.Errorf("incomplete ledger: %w", err)
		}
		r, err := decodeRecord(line[:len(line)-1], result.Count, prev)
		if err != nil {
			return result, err
		}
		switch r.Kind {
		case "experiment_started":
			var approval struct {
				Deadline   int64
				Experiment struct{ ID string }
			}
			if json.Unmarshal(r.Data, &approval) != nil || approval.Experiment.ID != id || approval.Deadline <= 0 || approval.Deadline >= 253402300799 || result.deadline != 0 {
				return result, errors.New("invalid experiment approval")
			}
			result.deadline = approval.Deadline
		case "workflow_finished":
			var end struct{ Reached *bool }
			if json.Unmarshal(r.Data, &end) != nil || end.Reached == nil {
				return result, errors.New("invalid workflow result")
			}
			result.delivered = *end.Reached
		}
		if r.Seq >= from && len(result.Events) < limit {
			result.Events = append(result.Events, r.event)
		}
		result.Count++
		prev = r.Hash
	}
	if result.deadline == 0 || string(head) != fmt.Sprintf(`{"count":%d,"hash":%q}`, result.Count, prev) {
		return result, errors.New("missing approval or mismatched ledger head")
	}
	if from > result.Count {
		return result, errors.New("event cursor beyond end of ledger")
	}
	return result, nil
}

func listExperiments() ([]experimentRow, error) {
	rows := []experimentRow{}
	if err := directories(".hb", experimentsDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return rows, nil
		}
		return nil, err
	}
	dirs, err := os.ReadDir(experimentsDir)
	if err != nil {
		return nil, err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		id := dirs[i].Name()
		if !experimentID.MatchString(id) {
			continue
		}
		h, err := readHistory(id, 0, 0)
		if errors.Is(err, noLedger) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("experiment %s: %w", id, err)
		}
		busy, err := running(filepath.Join(experimentsDir, id, "state"))
		if err != nil {
			return nil, err
		}
		stage := "stopped"
		switch {
		case busy:
			stage = "running"
		case h.delivered:
			stage = "delivered"
		case time.Now().Unix() >= h.deadline:
			stage = "expired"
		}
		rows = append(rows, experimentRow{id, stage, time.Unix(h.deadline, 0).UTC().Format("2006-01-02T15:04:05-07:00")})
	}
	return rows, nil
}
