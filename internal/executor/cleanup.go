package executor

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Ownership labels written on every container this package creates.
const (
	LabelOwner = "hb.owner"
	LabelRun   = "hb.run"
	LabelState = "hb.state"
)

// containerRecord is one line of <StateDir>/executor/containers.jsonl.
// "intent" is written before docker create (by name), "created" after it
// returns an ID, and "removed" once removal is verified.
type containerRecord struct {
	Event string `json:"event"`
	Name  string `json:"name"`
	ID    string `json:"id,omitempty"`
	Owner string `json:"owner"`
	Run   string `json:"run"`
	State string `json:"state"`
	Time  string `json:"time"`
}

var ledgerMu sync.Mutex

// StateLabel is the hb.state label value proving a container belongs to
// stateDir (a digest of its absolute, symlink-resolved path).
func StateLabel(stateDir string) string {
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		abs = stateDir
	}
	sum := sha256.Sum256([]byte(resolve(abs)))
	return hex.EncodeToString(sum[:16])
}

func ledgerPath(stateDir string) string {
	return filepath.Join(stateDir, "executor", "containers.jsonl")
}

func appendRecord(stateDir string, rec containerRecord) error {
	if rec.State == "" {
		rec.State = StateLabel(stateDir)
	}
	rec.Time = time.Now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	ledgerMu.Lock()
	defer ledgerMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(ledgerPath(stateDir)), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(ledgerPath(stateDir), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func readLedger(stateDir string) ([]containerRecord, error) {
	ledgerMu.Lock()
	defer ledgerMu.Unlock()
	f, err := os.Open(ledgerPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []containerRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var rec containerRecord
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Name != "" {
			out = append(out, rec)
		}
	}
	return out, sc.Err()
}

// pendingContainers folds the ledger into containers not yet removed,
// keyed by name in first-seen order, carrying the latest known ID.
func pendingContainers(recs []containerRecord) []containerRecord {
	byName := map[string]*containerRecord{}
	var order []string
	for _, r := range recs {
		cur, ok := byName[r.Name]
		if !ok {
			c := r
			byName[r.Name] = &c
			order = append(order, r.Name)
			cur = &c
		}
		if r.ID != "" {
			cur.ID = r.ID
		}
		cur.Event = r.Event
	}
	var out []containerRecord
	for _, n := range order {
		if byName[n].Event != "removed" {
			out = append(out, *byName[n])
		}
	}
	return out
}

// RecoveryReport lists what RecoverCleanup did. Refused entries were left
// untouched because ownership by (stateDir, owner) could not be proven.
type RecoveryReport struct {
	Removed     []string `json:"removed"`
	AlreadyGone []string `json:"already_gone"`
	Refused     []string `json:"refused"`
	Errors      []string `json:"errors,omitempty"`
}

// RecoverCleanup removes containers recorded in stateDir's ledger that are
// still present and provably owned by stateDir and owner (ledger owner plus
// hb.owner, hb.state and hb.run labels). Anything else is refused and left
// alone. It returns an error only when a removal was attempted and failed.
func RecoverCleanup(ctx context.Context, dockerBin, stateDir, owner string) (RecoveryReport, error) {
	var rep RecoveryReport
	if stateDir == "" || owner == "" {
		return rep, errors.New("executor: recovery needs a state dir and owner")
	}
	if dockerBin == "" {
		dockerBin = "docker"
	}
	recs, err := readLedger(stateDir)
	if err != nil {
		return rep, err
	}
	label := StateLabel(stateDir)
	var errs []error
	for _, rec := range pendingContainers(recs) {
		ref := rec.ID
		if ref == "" {
			ref = rec.Name
		}
		if rec.Owner != owner {
			rep.Refused = append(rep.Refused, ref)
			continue
		}
		doc, found, err := inspectContainer(ctx, dockerBin, ref)
		if err != nil {
			errs = append(errs, err)
			rep.Errors = append(rep.Errors, err.Error())
			continue
		}
		if !found {
			rep.AlreadyGone = append(rep.AlreadyGone, ref)
			errs = append(errs, appendRecord(stateDir, containerRecord{Event: "removed", Name: rec.Name, ID: rec.ID, Owner: owner, Run: rec.Run}))
			continue
		}
		l := doc.Config.Labels
		if l[LabelOwner] != owner || l[LabelState] != label || l[LabelRun] != rec.Run || (rec.ID != "" && doc.ID != rec.ID) {
			rep.Refused = append(rep.Refused, ref)
			continue
		}
		if err := removeContainer(ctx, dockerBin, doc.ID); err != nil {
			errs = append(errs, err)
			rep.Errors = append(rep.Errors, err.Error())
			continue
		}
		rep.Removed = append(rep.Removed, doc.ID)
		errs = append(errs, appendRecord(stateDir, containerRecord{Event: "removed", Name: rec.Name, ID: doc.ID, Owner: owner, Run: rec.Run}))
	}
	return rep, errors.Join(errs...)
}

// removeContainer force-removes id and verifies it is gone.
func removeContainer(ctx context.Context, bin, id string) error {
	if _, stderr, err := runDocker(ctx, bin, nil, "rm", "-f", id); err != nil && !strings.Contains(stderr, "No such") {
		return fmt.Errorf("executor: docker rm -f %s: %v: %s", id, err, stderr)
	}
	_, found, err := inspectContainer(ctx, bin, id)
	if err != nil {
		return err
	}
	if found {
		return fmt.Errorf("executor: container %s still present after rm", id)
	}
	return nil
}
