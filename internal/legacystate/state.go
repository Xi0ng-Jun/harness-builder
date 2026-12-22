// Package legacystate manages the ledger, locking, materials, and harness
// versions of a legacy --scenario DIR --state DIR directory.
package legacystate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/scenario"
)

type Object = map[string]any

const (
	ownerFile = "owner.json"
	stopFile  = "STOP"
)

// State represents an opened legacy state directory.
type State struct {
	Root      string
	LedgerDir string
	Scenario  *scenario.Scenario
	lockFile  *os.File
}

// Open opens (or initializes) root for the given scenario, verifying scenario
// identity if the ledger already exists.
func Open(root string, sc *scenario.Scenario) (*State, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	abs = filepath.Clean(abs)
	if sc == nil {
		return nil, errors.New("scenario is required")
	}
	ledgerDir := filepath.Join(abs, "ledger")
	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		return nil, err
	}
	s := &State{Root: abs, LedgerDir: ledgerDir, Scenario: sc}
	hash, err := sc.Hash()
	if err != nil {
		return nil, err
	}
	prev, err := s.Last("scenario")
	if err != nil {
		return nil, err
	}
	if prev == nil {
		if err := s.Append("scenario", Object{
			"root": sc.Root,
			"hash": hash,
		}); err != nil {
			return nil, err
		}
		if _, err := SaveHarness(s, sc.InitialHarness, "initial harness"); err != nil {
			return nil, err
		}
	} else if prevHash, _ := prev["hash"].(string); prevHash != "" && prevHash != hash {
		// Allow scenario changes only if limits_changed recorded the latest hash.
		latest, _ := s.Last("limits_changed")
		if latest == nil || latest["scenario_hash"] != hash {
			return nil, fmt.Errorf("scenario changed since state was initialized (expected %s, got %s)", prevHash, hash)
		}
	}
	return s, nil
}

// Read opens an existing state directory without modifying it.
func Read(root string) (*State, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	abs = filepath.Clean(abs)
	ledgerDir := filepath.Join(abs, "ledger")
	info, err := os.Lstat(ledgerDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("state directory has no valid ledger")
	}
	s := &State{Root: abs, LedgerDir: ledgerDir}
	if _, err := s.Entries(); err != nil {
		return nil, err
	}
	if prev, err := s.Last("scenario"); err == nil && prev != nil {
		if sr, ok := prev["root"].(string); ok && sr != "" {
			if sc, err := scenario.Load(sr); err == nil {
				s.Scenario = sc
			}
		}
	}
	return s, nil
}

// IsLegacyState reports whether root contains a legacy (non-study, non-experiment) ledger.
func IsLegacyState(root string) bool {
	if root == "" {
		return false
	}
	ledgerFile := filepath.Join(root, "ledger", "ledger.jsonl")
	if _, err := os.Stat(ledgerFile); err != nil {
		return false
	}
	s := &State{Root: root, LedgerDir: filepath.Join(root, "ledger")}
	if study, _ := s.Last("study_registered"); study != nil {
		return false
	}
	if sr, _ := s.Last("study_round"); sr != nil {
		return false
	}
	if exp, _ := s.Last("experiment_started"); exp != nil {
		return false
	}
	return true
}

// Append writes a canonical JSON event to the ledger.
func (s *State) Append(kind string, data Object) error {
	if data == nil {
		data = Object{}
	}
	raw, err := identity.Canonical(data)
	if err != nil {
		return err
	}
	_, err = ledger.Append(s.LedgerDir, []ledger.Entry{{Kind: kind, Data: raw}})
	return err
}

// Entries verifies and reads all ledger records.
func (s *State) Entries() ([]ledger.Record, error) {
	if _, err := os.Lstat(filepath.Join(s.LedgerDir, "ledger.jsonl")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var out []ledger.Record
	_, err := ledger.Read(s.LedgerDir, func(r ledger.Record) error {
		out = append(out, r)
		return nil
	})
	return out, err
}

// Last returns the decoded payload of the last record with the given kind, or nil.
func (s *State) Last(kind string) (Object, error) {
	recs, err := s.Entries()
	if err != nil {
		return nil, err
	}
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Kind != kind {
			continue
		}
		var obj Object
		if err := json.Unmarshal(recs[i].Data, &obj); err != nil {
			return nil, err
		}
		return obj, nil
	}
	return nil, nil
}

// Lock acquires an exclusive non-blocking flock and records owner.json.
func (s *State) Lock(cmd string) error {
	path := filepath.Join(s.Root, "state.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return errors.New("ALREADY_RUNNING: state directory is in use")
	}
	s.lockFile = f
	_ = os.Remove(filepath.Join(s.Root, stopFile))
	meta, _ := json.Marshal(Object{"pid": os.Getpid(), "command": cmd, "started": time.Now().UTC().Format(time.RFC3339)})
	_ = os.WriteFile(filepath.Join(s.Root, ownerFile), meta, 0o600)
	return nil
}

// Close releases the flock and removes owner.json if held.
func (s *State) Close() {
	if s.lockFile != nil {
		_ = os.Remove(filepath.Join(s.Root, ownerFile))
		_ = syscall.Flock(int(s.lockFile.Fd()), syscall.LOCK_UN)
		_ = s.lockFile.Close()
		s.lockFile = nil
	}
}

// RequestStop writes the STOP flag file for a running session.
func (s *State) RequestStop() error {
	return os.WriteFile(filepath.Join(s.Root, stopFile), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// Stopped reports whether a stop has been requested.
func (s *State) Stopped() bool {
	_, err := os.Stat(filepath.Join(s.Root, stopFile))
	return err == nil
}

// Verify checks ledger integrity, materials, and harness versions.
func (s *State) Verify() ([]string, error) {
	var problems []string
	if _, err := s.Entries(); err != nil {
		return append(problems, "ledger: "+err.Error()), err
	}
	if mp, err := VerifyMaterials(s); err == nil {
		problems = append(problems, mp...)
	} else {
		problems = append(problems, "materials: "+err.Error())
	}
	if vp, err := VerifyVersions(s); err == nil {
		problems = append(problems, vp...)
	} else {
		problems = append(problems, "versions: "+err.Error())
	}
	return problems, nil
}

func isRegularNoLink(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("symlink not allowed: %s", path)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("unsupported file type: %s", path)
	}
	if strings.Contains(filepath.Base(path), "\x00") {
		return errors.New("invalid filename")
	}
	return nil
}
