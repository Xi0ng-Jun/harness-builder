package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
	"harness-builder/internal/scenario"
)

func frozen(state string) bool {
	_, err := os.Lstat(filepath.Join(state, "frozen"))
	return err == nil
}

func within(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// legacyAddMaterial registers a folder before approval. It becomes part of
// the proposal (and its plan ID); after freezing nothing new is accepted.
func legacyAddMaterial(io legacyIO, scen, state string, o legacyOptions) int {
	if frozen(state) {
		return io.fail(errors.New("Plan frozen; new materials are no longer accepted"))
	}
	sc, err := scenario.Load(scen)
	if err != nil {
		return io.fail(err)
	}
	src, err := filepath.Abs(o.positional[0])
	if err != nil {
		return io.fail(err)
	}
	for _, other := range []string{sc.Root, state, plan.ScenarioQualification(sc.Root)} {
		if within(other, src) || within(src, other) {
			return io.fail(errors.New("materials must stay apart from the scenario, its validation and the state"))
		}
	}
	info, err := os.Lstat(src)
	if err != nil || !info.IsDir() {
		return io.fail(fmt.Errorf("%s: materials must be directories without symbolic links", o.positional[0]))
	}
	if err = filepath.WalkDir(src, func(_ string, e os.DirEntry, err error) error {
		if err == nil && e.Type()&os.ModeSymlink != 0 {
			return errors.New("symbolic link")
		}
		return err
	}); err != nil {
		return io.fail(fmt.Errorf("%s: materials must be directories without symbolic links", o.positional[0]))
	}
	root := filepath.Join(state, plan.PendingMaterials)
	if err = os.MkdirAll(root, 0700); err != nil {
		return io.fail(err)
	}
	entries, _ := os.ReadDir(root)
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			n++
		}
	}
	dest := filepath.Join(root, fmt.Sprintf("%06d", n), filepath.Base(src))
	if err = os.CopyFS(dest, os.DirFS(src)); err != nil {
		return io.fail(err)
	}
	hash, err := identity.Tree(dest)
	if err != nil {
		return io.fail(err)
	}
	want, err := identity.Tree(src)
	if err != nil || want != hash {
		os.RemoveAll(filepath.Dir(dest))
		return io.fail(errors.New("Materials changed while copying"))
	}
	entry := map[string]any{"material": filepath.Base(src), "hash": hash, "note": o.note, "source": src}
	raw, _ := identity.Canonical(entry)
	if err = configfile.Create(filepath.Join(root, fmt.Sprintf("%06d.json", n)), append(raw, '\n')); err != nil {
		return io.fail(err)
	}
	return io.ok(entry, fmt.Sprintf("added material %s (preview again: the plan ID changed)", filepath.Base(src)), 0)
}

var limitKeys = []string{"run_seconds", "score_seconds", "enter_seconds", "run_budget", "dev_budget", "dev_seconds", "parallel_runs"}

// legacyLimits shows the limits or, before approval, changes them in
// scenario.json. A frozen plan keeps the limits it was approved with.
func legacyLimits(io legacyIO, scen, state string, o legacyOptions) int {
	path := filepath.Join(scen, scenario.ConfigName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return io.fail(err)
	}
	decoded, err := identity.Decode(raw)
	if err != nil {
		return io.fail(err)
	}
	config := decoded.(map[string]any)
	before, _ := config["limits"].(map[string]any)
	if len(o.positional) == 0 {
		b, _ := json.MarshalIndent(before, "", "  ")
		return io.ok(map[string]any{"limits": before}, string(b), 0)
	}
	if frozen(state) {
		return io.fail(errors.New("Plan frozen; edit the source development limits and approve a new plan"))
	}
	after := map[string]any{}
	for k, v := range before {
		after[k] = v
	}
	for _, item := range o.positional {
		key, text, ok := strings.Cut(item, "=")
		if !ok || !contains(limitKeys, key) {
			return io.fail(usageError("%q: write KEY=VALUE with KEY one of %v", item, limitKeys))
		}
		v, err := identity.Decode([]byte(text))
		if err != nil {
			return io.fail(usageError("%q: the value must be JSON: a number, null, or an object of caps", item))
		}
		after[key] = v
	}
	if _, err = scenario.CheckLimits(after); err != nil {
		return io.fail(err)
	}
	changed := map[string]any{}
	for k, v := range after {
		a, _ := identity.Canonical(v)
		b, _ := identity.Canonical(before[k])
		if string(a) != string(b) {
			changed[k] = map[string]any{"before": before[k], "after": v}
		}
	}
	if len(changed) > 0 {
		config["limits"] = after
		out, err := json.MarshalIndent(config, "", "  ")
		if err != nil {
			return io.fail(err)
		}
		if err = configfile.Replace(path, append(out, '\n')); err != nil {
			return io.fail(err)
		}
	}
	return io.ok(map[string]any{"changed": changed, "limits": after}, fmt.Sprintf("changed %d limit(s); preview again before approval", len(changed)), 0)
}

// legacyCheck tries the scenario's commands once without a model, like the
// original access check. It needs no approval and spends no model budget.
func legacyCheck(io legacyIO, scen, state string, o legacyOptions) int {
	sc, err := scenario.Load(scen)
	if err != nil {
		return io.fail(err)
	}
	task := o.task
	if task == "" {
		task = sc.Practice[0]
	}
	if !contains(sc.Practice, task) {
		return io.fail(fmt.Errorf("task %q is not a public practice task", task))
	}
	limit, hasLimit := sc.Limits["run_seconds"].(float64)
	if o.seconds > 0 && hasLimit && o.seconds > limit {
		return io.fail(fmt.Errorf("seconds %v is more than the limit of %v for one run", o.seconds, limit))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := runAccessCheck(ctx, sc, state, task, o)
	if err != nil {
		return io.fail(err)
	}
	code := 0
	if res["ok"] != true {
		code = 1
	}
	return io.ok(res, fmt.Sprintf("check ok=%v task=%s", res["ok"], task), code)
}
