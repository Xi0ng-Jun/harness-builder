package qualification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
)

type Session struct {
	Request
	Only   string `json:"only"`
	Resume bool   `json:"resume"`
}

// A session never publishes a complete report before the original inputs have
// been checked again. The same callbacks work with a staged or native project.
type Runner interface {
	Prepare(context.Context, string) error
	Execute(context.Context, string, int, string) error
	Recheck(context.Context) error
}

var ErrBusy = errors.New("qualification is already running")

func lock(root string) (*os.File, error) {
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if !directory(root) {
		return nil, errors.New("expected private qualification directory")
	}
	path := filepath.Join(root, "qualification.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, errors.New("invalid qualification lock")
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	if err = f.Truncate(0); err == nil {
		_, err = fmt.Fprintf(f, `{"what":"plan --test","pid":%d}`, os.Getpid())
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func write(path string, data object) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return configfile.Replace(path, append(raw, '\n'))
}

// All or nothing: one changed result invalidates the recovery set. Never use
// the presence of a result file alone as a successful checkpoint.
func (s Session) recover(marker, key string) (string, map[string]object) {
	if !s.Resume {
		return "", nil
	}
	saved, err := readObject(marker)
	if err != nil || saved["complete"] != false || saved["identity"] != key {
		return "", nil
	}
	name, _ := saved["directory"].(string)
	passed, ok := saved["passed"].(object)
	folder := filepath.Join(s.Root, name)
	if !ok || !strings.HasPrefix(name, "validation-") || filepath.Base(name) != name || !directory(folder) {
		return "", nil
	}
	recovered := map[string]object{}
	for _, id := range s.Order {
		hash, ok := passed[id]
		if !ok {
			continue
		}
		path := filepath.Join(folder, id)
		if !directory(path) {
			return "", nil
		}
		raw, err := readObject(filepath.Join(path, "result.json"))
		if err != nil {
			return "", nil
		}
		row, err := evaluate(raw, path, id, s.Sides[id], s.sample(id))
		if err != nil || row["passed"] != true {
			return "", nil
		}
		if digest, err := identity.Digest(row); err != nil || digest != hash {
			return "", nil
		}
		recovered[id] = raw
	}
	if len(recovered) != len(passed) {
		return "", nil
	}
	return name, recovered
}

func (s Session) sample(id string) object { return s.Binding["checks"].(object)[id].(object) }

func (s Session) Run(ctx context.Context, runner Runner) (object, error) {
	key, selected, err := s.validate()
	if err != nil {
		return nil, err
	}
	if s.Only != "" && (!s.Resume || !selected[s.Only] || s.Sides[s.Only] != "practice") {
		return nil, errors.New("Select a public practice case with validation samples.")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	guard, err := lock(s.Root)
	if err != nil {
		return nil, err
	}
	defer guard.Close()
	defer guard.Truncate(0)
	if s.Only != "" {
		if rows, ok := s.Read().Report["tasks"].([]any); ok {
			for i, id := range s.Order {
				if id == s.Only {
					return rows[i].(object), nil
				}
			}
		}
	}
	marker := filepath.Join(s.Root, key+".json")
	previous, recovered := s.recover(marker, key)
	dest, err := os.MkdirTemp(s.Root, "validation-")
	if err != nil {
		return nil, err
	}
	name := filepath.Base(dest)
	passed := object{}
	checkpoint := object{"directory": name, "complete": false, "identity": key, "passed": passed}
	rows := make([]any, len(s.Order))
	resumed := []any{}
	if len(recovered) > 0 {
		checkpoint["previous"] = previous
		for i, id := range s.Order {
			raw, ok := recovered[id]
			if !ok {
				continue
			}
			folder := filepath.Join(dest, id)
			if err = os.Mkdir(folder, 0700); err != nil {
				return nil, err
			}
			if err = write(filepath.Join(folder, "result.json"), raw); err != nil {
				return nil, err
			}
			row, err := evaluate(raw, folder, id, s.Sides[id], s.sample(id))
			if err != nil {
				return nil, err
			}
			rows[i] = row
			resumed = append(resumed, id)
			if passed[id], err = identity.Digest(row); err != nil {
				return nil, err
			}
		}
	}
	if err = write(marker, checkpoint); err != nil {
		return nil, err
	}
	if err = runner.Prepare(ctx, dest); err != nil {
		return nil, err
	}
	for i, id := range s.Order {
		if rows[i] != nil || s.Only != "" && s.Only != id {
			continue
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		folder := filepath.Join(dest, id)
		if err = runner.Execute(ctx, dest, i+1, id); err != nil {
			return nil, err
		}
		row, err := checked(folder, id, s.Sides[id], s.sample(id))
		if err != nil {
			return nil, fmt.Errorf("%s: cannot verify qualification result: %w", id, err)
		}
		rows[i] = row
		if s.Resume && row["passed"] == true {
			if passed[id], err = identity.Digest(row); err != nil {
				return nil, err
			}
			if err = write(marker, checkpoint); err != nil {
				return nil, err
			}
		}
	}
	if err = runner.Recheck(ctx); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if s.Only != "" {
		for i, id := range s.Order {
			if id == s.Only {
				return rows[i].(object), nil
			}
		}
	}
	record := object{"identity": key, "evaluation_id": s.Binding["evaluation"], "tasks": rows}
	if len(resumed) > 0 {
		record["resumed"], record["previous"] = resumed, previous
	}
	digest, err := identity.Digest(record)
	if err != nil {
		return nil, err
	}
	raw, err := identity.Canonical(record)
	if err != nil {
		return nil, err
	}
	if err = configfile.Replace(filepath.Join(dest, "summary.json"), append(raw, '\n')); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return nil, write(marker, object{"directory": name, "complete": true, "digest": digest})
}
