package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"harness-builder/internal/ledger"
)

const experimentsDir = ".hb/experiments"

var experimentID = regexp.MustCompile(`^[0-9]{6}$`)

type experimentRow struct {
	ID       string `json:"id"`
	Stage    string `json:"stage"`
	Deadline string `json:"deadline"`
}

type event = ledger.Event

type history struct {
	Events    []event
	Count     int
	deadline  int64
	delivered bool
	examStage string
	staged    string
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

var noLedger = ledger.ErrMissing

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
	head, err := ledger.Read(dir, func(r ledger.Record) error {
		switch r.Kind {
		case "experiment_started":
			var approval struct {
				Deadline   int64
				Experiment struct{ ID string }
			}
			if json.Unmarshal(r.Data, &approval) != nil || approval.Experiment.ID != id || approval.Deadline <= 0 || approval.Deadline >= 253402300799 || result.deadline != 0 {
				return errors.New("invalid experiment approval")
			}
			result.deadline = approval.Deadline
		case "exam_started", "exam_closed":
			result.examStage = "exam_incomplete"
		case "exam_finished":
			result.examStage = "examined"
		case "workflow_finished":
			var end struct {
				Reached *bool
				Target  string
			}
			if json.Unmarshal(r.Data, &end) != nil || end.Reached == nil {
				return errors.New("invalid workflow result")
			}
			// An intermediate stage reached under a narrower approval is not a delivery.
			result.delivered = *end.Reached && (end.Target == "" || end.Target == "deliver")
			result.staged = ""
			if *end.Reached && (end.Target == "baseline" || end.Target == "develop") {
				result.staged = end.Target
			}
		}
		if r.Seq >= from && len(result.Events) < limit {
			result.Events = append(result.Events, r.Event)
		}
		return nil
	})
	if err != nil {
		return history{}, err
	}
	result.Count = head.Count
	if result.deadline == 0 {
		return result, errors.New("missing experiment approval")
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
		case h.examStage != "":
			stage = h.examStage
		case busy:
			stage = "running"
		case h.delivered:
			stage = "delivered"
		case time.Now().Unix() >= h.deadline:
			stage = "expired"
		case h.staged != "":
			stage = h.staged + "_reached"
		}
		rows = append(rows, experimentRow{id, stage, time.Unix(h.deadline, 0).UTC().Format("2006-01-02T15:04:05-07:00")})
	}
	return rows, nil
}
