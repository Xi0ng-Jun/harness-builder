package experiment

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
)

func (d *developer) researchWorkspace(templates Object, current string) (string, error) {
	for _, dir := range []string{"research/experiments", "candidates", "tools"} {
		if _, err := ensure(d.workspace, dir); err != nil {
			return "", err
		}
	}
	notes := filepath.Join(d.workspace, "research/progress.md")
	if st, err := os.Lstat(notes); errors.Is(err, os.ErrNotExist) {
		if err := configfile.Create(notes, []byte(templates["progress.md"].(string))); err != nil {
			return "", err
		}
	} else if err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return "", errors.New("expected unlinked research notes")
	}
	if d.Plan.Method["name"] == "research-v2" {
		if err := d.prepareResearcher(); err != nil {
			return "", err
		}
		for _, file := range []string{"engineering.md", "researcher.md"} {
			if err := configfile.Create(filepath.Join(d.dir, file), []byte(templates[file].(string))); err != nil {
				return "", err
			}
		}
	}
	return d.researchSnapshot(current)
}

// Preserve first-seen order, but show the final disposition of each run.
type practiceLog struct {
	predictions predictionLog
	rows        []Object
	index       map[string]int
	hashes      map[string]string
}

func (p *practiceLog) observe(kind string, seq int, data Object, sides map[string]string) {
	p.predictions.observe(kind, seq, data, sides)
	version, _ := data["version"].(string)
	if kind == "harness_saved" {
		p.hashes[version], _ = data["hash"].(string)
		return
	}
	if kind != "run_started" && kind != "run_finished" && kind != "run_aborted" {
		return
	}
	task, _ := data["task"].(string)
	run, _ := data["run"].(string)
	if sides[task] != "practice" || run == "" || data["area"] != "dev" || data["pool"] != "dev" && data["pool"] != "baseline" {
		return
	}
	data["status"] = strings.TrimPrefix(kind, "run_")
	if i, ok := p.index[run]; ok {
		p.rows[i] = data
	} else {
		p.index[run] = len(p.rows)
		p.rows = append(p.rows, data)
	}
}

func (p *practiceLog) review(tasks []string, version string) Object {
	result := practiceReview(tasks, p.rows, p.hashes, version)
	if gaps := p.predictions.misses(version); len(gaps) > 0 {
		result["misses_without_rerun"] = gaps[:min(len(gaps), 5)]
		if len(gaps) > 5 {
			result["misses_without_rerun_total"] = len(gaps)
		}
	}
	return result
}

func (d *developer) researchSnapshot(current string) (string, error) {
	practice := d.Plan.Project.Tasks.Practice
	p := practiceLog{index: map[string]int{}, hashes: map[string]string{}}
	pending, gaps := map[string]bool{}, map[string]bool{}
	for _, task := range practice {
		gaps[task] = true
	}
	var saved, named, fallback any
	checks, recent := []any{}, []any{}
	shared := []any{}
	prior := 0
	err := d.history(func(kind string, seq int, data Object) error {
		p.observe(kind, seq, data, d.Plan.Session.Sides)
		id, _ := data["id"].(string)
		switch kind {
		case "dev_session_started":
			prior++
		case "harness_saved":
			if saved == nil && data["hash"] == current {
				saved = data["version"]
			}
		case "batch_queued", "op_request":
			pending[id] = true
		case "batch_done", "op_done":
			delete(pending, id)
		case "delivery_designated":
			named = data["version"]
		case "delivery_fallback":
			fallback = data["version"]
		case "experience_saved":
			shared = append(shared, data["version"])
		case "delivery_checked":
			checks = append(checks, Object{"version": data["version"], "outcome": data["outcome"], "run": data["run"]})
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	for i, row := range p.rows {
		obs := practiceObservation(row)
		if obs.Version == "v0" && obs.Hash == p.hashes["v0"] && practiceExclusion(obs, practiceText(row, "status")) == "" {
			delete(gaps, obs.Task)
		}
		if i >= len(p.rows)-10 {
			recent = append(recent, Object{"task": row["task"], "run": row["run"], "status": row["status"], "version": row["version"], "score": row["score"]})
		}
	}
	remaining := Object{}
	if n := d.Plan.Project.Developer.Requests; n > 0 {
		remaining["requests"] = max(0, n-d.proxy.PoolUsage("dev")["requests"].(int64))
	}
	view := Object{"prior_sessions": prior, "used_seconds": d.used, "remaining_seconds": finiteOrNil(max(0, d.remaining)), "remaining": remaining,
		"baseline_gaps": slices.Sorted(maps.Keys(gaps)), "pending_requests": slices.Sorted(maps.Keys(pending)),
		"workspace_version": saved, "unsaved": saved == nil, "versions": len(p.hashes), "nomination": named,
		"delivery_checks": checks[max(0, len(checks)-5):], "recent_runs": recent}
	if d.Plan.Method["name"] == "research-v2" {
		reviews := Object{}
		for _, id := range []any{saved, named, fallback} {
			if v, ok := id.(string); ok && v != "v0" && reviews[v] == nil {
				reviews[v] = p.review(practice, v)
			}
		}
		view["fallback"], view["practice_reviews"] = fallback, reviews
		folders := []string{}
		for i := range d.Plan.Inputs["materials"].([]any) {
			folders = append(folders, fmt.Sprintf("%06d", i))
		}
		view["recent_predictions"], view["shared_experience"], view["material_folders"] = p.predictions.recent(), shared, folders
	}
	raw, err := identity.Canonical(view)
	return string(raw), err
}

func (r *Runtime) checkedChoice(version, hash string) error {
	if !versionName.MatchString(version) || hash == "" {
		return errors.New("expected a saved version")
	}
	dir := r.versionPath(version)
	if got, err := r.candidate(dir); err != nil || got != hash {
		return errors.New("the stored version differs from the nomination")
	}
	// The approved worker supplies the entry point, outside the editable tree.
	if raw, err := os.ReadFile(filepath.Join(dir, "MANIFEST.md")); err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("MANIFEST.md is missing or empty")
	}
	if r.Plan.Scenario != nil {
		// A scenario harness is started through its own executable entry point.
		if info, err := os.Lstat(filepath.Join(dir, "start")); err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			return errors.New("start is missing or not executable")
		}
	}
	return nil
}

// Expiry may consume only the most recent explicit fallback, and only once.
func (r *Runtime) useFallback() (bool, error) {
	var choice Object
	var seq int
	err := r.history(func(kind string, n int, data Object) error {
		switch kind {
		case "delivery_fallback":
			choice, seq = data, n
		case "delivery_designated":
			choice = nil
		}
		return nil
	})
	if err != nil || choice == nil {
		return false, err
	}
	if err := r.checkedChoice(practiceText(choice, "version"), practiceText(choice, "hash")); err != nil {
		return false, err
	}
	choice["fallback"] = seq
	err = r.begin(event{"delivery_designated", choice})
	return err == nil, err
}
