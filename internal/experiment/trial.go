package experiment

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
	"harness-builder/internal/window"
)

func exposureFile(dir, name string, flags int) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|flags, 0600)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, errors.New("expected a private unlinked exposure file")
	}
	return f, nil
}

// Persist the disclosure before a worker receives the case. Never roll this
// back on a timeout, unsuccessful solver response or lost client connection.
func disclose(dir string, t *plan.Trial) error {
	row := maps.Clone(t.Candidate)
	row["time"], row["plan_id"] = time.Now().UTC().Format(stamp), t.ID
	raw, err := identity.Canonical(row)
	if err != nil {
		return err
	}
	f, err := exposureFile(dir, "exposures.jsonl", os.O_APPEND)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() > 0 {
		var last [1]byte
		if _, err = f.ReadAt(last[:], st.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			raw = append([]byte{'\n'}, raw...)
		}
	}
	if _, err = f.Write(append(raw, '\n')); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	for _, path := range []string{dir, filepath.Dir(dir)} {
		parent, err := os.Open(path)
		if err != nil {
			return err
		}
		if err = errors.Join(parent.Sync(), parent.Close()); err != nil {
			return err
		}
	}
	return nil
}

// settleTrial decides how a trial attempt ended. Several components enforce
// the same project deadline: the gateway refuses new calls by wall clock and
// cancels in-flight calls, which makes the solver exit and its run complete
// with an invalid record. That can happen before this context's own timer has
// fired, so the wall clock is authoritative: once the window has closed the
// outcome is TIME_LIMIT, never an ordinary failed trial. A user interrupt or an
// upstream failure inside the window keeps its own result.
func settleTrial(ctx context.Context, end, now time.Time, err error) error {
	if !end.IsZero() && !now.Before(end) {
		return context.DeadlineExceeded
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func Try(ctx context.Context, t *plan.Trial, accepted string) (Object, error) {
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		return nil, errors.New("INTAKE_ONLY: trial execution requires separate authorization")
	}
	ctx, cancel := window.Bound(ctx, t.Plan.Project.Deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if accepted == "" || accepted != t.ID {
		return nil, errors.New("PLAN_CHANGED: trial changed or already used; confirm a fresh single attempt")
	}
	if t.Plan.Project.RequiresTrustedNative("solver", "verifier") && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	if len(t.Plan.Project.Station.LaunchIssues()) != 0 {
		return nil, errors.New("MODEL_ENV_REQUIRED: configure model access")
	}
	dir, err := ensure(t.Plan.Project.Root, ".hb")
	if err != nil {
		return nil, err
	}
	lock, err := exposureFile(dir, "exposures.lock", 0)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("ALREADY_RUNNING: trial in progress")
		}
		return nil, err
	}
	if err = t.Recheck(ctx); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "hb-try-")
	if err != nil {
		return nil, err
	}
	defer func() {
		filepath.WalkDir(tmp, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		})
		os.RemoveAll(tmp)
	}()
	scene, err := t.Stage(ctx, tmp)
	if err != nil {
		return nil, err
	}
	s := Session{Plan: t.Plan, State: tmp, Log: filepath.Join(tmp, "ledger")}
	if end, ok := ctx.Deadline(); ok {
		s.Deadline = end
	}
	if err = os.Mkdir(s.Log, 0700); err != nil {
		return nil, err
	}
	r, err := s.startGateway(ctx, scene)
	if err != nil {
		return nil, err
	}
	defer r.Stop()
	if err = t.Recheck(ctx); err != nil {
		return nil, err
	}
	if err = disclose(dir, t); err != nil {
		return nil, err
	}
	a := r.initial("try", "try", t.Task)
	a.harness = filepath.Join(scene, "harness")
	record, err := r.run(ctx, a)
	if err = settleTrial(ctx, s.Deadline, time.Now(), err); err != nil {
		return nil, errors.Join(err, errors.New("trial interrupted; exposure retained"))
	}
	result := t.Proposal()
	result["score"] = scoreValue(filepath.Join(tmp, "try/runs", record["run"].(string)))
	result["usage"], result["invalid"] = record["usage"], record["invalid"]
	result["next_action"] = "plan"
	if !t.HasExam {
		result["next_action"] = "add_independent_cases"
	}
	return result, nil
}
