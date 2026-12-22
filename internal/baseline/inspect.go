// Package baseline verifies an imported set of approved practice baselines.
package baseline

import (
	"encoding/json"
	"errors"
	"fmt"
	"harness-builder/internal/identity"
	"io"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

type Object = map[string]any
type Spec struct {
	Contract, Harness, ScoreFile, ScoreKey string
	Practice                               []string
	Settings                               Object
	Seconds                                any
}

var runID, errArchive, errContract, errRuns, errRunID, errModel, errInvalid = regexp.MustCompile(`^r[0-9]+$`), errors.New("Baseline archive changed; prepare a new experiment"), errors.New("Imported baseline does not match the solver, tasks or evaluator"), errors.New("Need exactly one distinct baseline per practice task"), errors.New("Invalid imported run ID"), errors.New("Expected one consistent solver response model across the baseline"), errors.New("Invalid baseline archive")

type failure struct{ err error }

func fail(err error) { panic(failure{err}) }
func must(ok bool, err error) {
	if !ok {
		fail(err)
	}
}
func mustErr(err error)             { must(err == nil, err) }
func badRecord(task string) error   { return fmt.Errorf("Incompatible baseline record for %s", task) }
func item(o Object, key string) any { v, ok := o[key]; must(ok, errInvalid); return v }
func object(v any) Object           { o, ok := v.(Object); must(ok, errInvalid); return o }
func finite(f float64) bool         { return !math.IsInf(f, 0) && !math.IsNaN(f) }
func catch(err *error) {
	if r := recover(); r != nil {
		*err = errInvalid
		if f, ok := r.(failure); ok {
			*err = f.err
		}
	}
}

// Contract hashes the solver-visible scene inputs, excluding private samples.
func Contract(scene string, cfg Object) (out string, err error) {
	defer catch(&err)
	info, e := os.Lstat(scene)
	must(e == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0, errors.New("invalid scene directory"))
	entries, e := os.ReadDir(scene)
	mustErr(e)
	files := Object{}
	for _, entry := range entries {
		name := entry.Name()
		if name == "private" || name == "scenario.json" || name == "evaluation.toml" || name == "__pycache__" {
			continue
		}
		path := filepath.Join(scene, name)
		hash, e := identity.File(path)
		if entry.IsDir() {
			hash, e = identity.Tree(path)
		}
		mustErr(e)
		files[name] = hash
	}
	models := maps.Clone(object(cfg["models"]))
	maps.DeleteFunc(models, func(key string, _ any) bool { return strings.HasPrefix(key, "developer") })
	settings := Object{}
	if value := cfg["solver_settings"]; value != nil {
		settings = object(value)
	}
	config := Object{"tasks": item(cfg, "tasks"), "commands": item(cfg, "commands"), "score": item(cfg, "score"), "split": item(cfg, "split"), "exam": item(cfg, "exam"), "initial_harness": item(cfg, "initial_harness")}
	rawLimits := object(cfg["limits"])
	limits := Object{"run_seconds": item(rawLimits, "run_seconds"), "run_budget": item(rawLimits, "run_budget"), "score_seconds": item(rawLimits, "score_seconds")}
	out, e = identity.Digest(Object{"files": files, "config": config, "models": models, "settings": settings, "limits": limits})
	mustErr(e)
	return out, nil
}
func readRegular(path string) ([]byte, error) {
	f, e := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil || !info.Mode().IsRegular() {
		return nil, errInvalid
	}
	return io.ReadAll(f)
}
func readValue(path string) any {
	raw, e := readRegular(path)
	mustErr(e)
	value, e := identity.Decode(raw)
	must(e == nil, errInvalid)
	return value
}

func ratF(f float64) (*big.Rat, bool) {
	r := new(big.Rat)
	return r, r.SetFloat64(f) != nil
}
func rational(v any) (*big.Rat, bool) {
	switch x := v.(type) {
	case json.Number:
		s := string(x)
		if !strings.ContainsAny(s, ".eE") {
			return new(big.Rat).SetString(s)
		}
		f, e := strconv.ParseFloat(s, 64)
		if e != nil && !errors.Is(e, strconv.ErrRange) {
			return nil, false
		}
		return ratF(f)
	case float64:
		return ratF(x)
	case int, int64:
		return new(big.Rat).SetString(fmt.Sprint(x))
	}
	return nil, false
}
func numEq(a, b any) bool {
	ra, oka := rational(a)
	rb, okb := rational(b)
	return oka && okb && ra.Cmp(rb) == 0
}
func equal(a, b any) bool { return numEq(a, b) || reflect.DeepEqual(a, b) }
func parseScore(s string) (f float64, ok bool) {
	f, e := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f, finite(f) && (e == nil || errors.Is(e, strconv.ErrRange))
}
func scoreValue(dir string, spec Spec) (float64, bool) {
	if spec.ScoreFile == "" || filepath.IsAbs(spec.ScoreFile) || !filepath.IsLocal(spec.ScoreFile) || strings.ContainsRune(spec.ScoreFile, 0) {
		return 0, false
	}
	raw, e := readRegular(filepath.Join(dir, "score", spec.ScoreFile))
	if e != nil {
		return 0, false
	}
	if spec.ScoreKey == "" {
		return parseScore(string(raw))
	}
	value, e := identity.Decode(raw)
	if e != nil {
		return 0, false
	}
	for _, key := range strings.Split(spec.ScoreKey, ".") {
		obj, ok := value.(Object)
		if !ok {
			return 0, false
		}
		if value, ok = obj[key]; !ok {
			return 0, false
		}
	}
	if b, ok := value.(bool); ok {
		return map[bool]float64{true: 1}[b], true
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	return parseScore(string(number))
}

// Inspect verifies the frozen archive and records against the approved contract.
func Inspect(folder, expected string, spec Spec) (out Object, err error) {
	defer catch(&err)
	must(expected != "" && folder != "" && filepath.IsAbs(folder) && filepath.Clean(folder) == folder, errArchive)
	hash, e := identity.ArchiveTree(folder)
	must(e == nil && hash == expected, errArchive)
	manifest := object(readValue(filepath.Join(folder, "manifest.json")))
	contract, ok := item(manifest, "contract").(string)
	must(ok && contract == spec.Contract, errContract)
	runs, ok := item(manifest, "runs").(Object)
	must(ok, errRuns)
	practice := map[string]bool{}
	for _, task := range spec.Practice {
		practice[task] = true
	}
	must(len(runs) == len(practice), errRuns)
	seen, settings := map[string]bool{}, spec.Settings
	if settings == nil {
		settings = Object{}
	}
	var models any
	prev := ""
	orderedTasks := slices.Sorted(maps.Keys(runs))
	for _, task := range orderedTasks {
		rid, ok := runs[task].(string)
		must(ok, errInvalid)
		must(practice[task], errRuns)
		must(!seen[rid], errRuns)
		seen[rid] = true
		must(runID.MatchString(rid), errRunID)
	}
	for _, task := range orderedTasks {
		rid := runs[task].(string)
		dir := filepath.Join(folder, rid)
		row := object(readValue(filepath.Join(dir, "record.json")))
		usage := object(item(row, "usage"))
		actual, ok := item(usage, "response_models").([]any)
		must(ok && len(actual) == 1, errModel)
		name, ok := actual[0].(string)
		must(ok && name != "" && (prev == "" || name == prev), errModel)
		prev, models = name, actual
		for _, field := range [][2]any{{"run", rid}, {"task", task}, {"area", "dev"}, {"pool", "baseline"}, {"version", "v0"}, {"harness_hash", spec.Harness}, {"run_seconds", spec.Seconds}} {
			must(equal(item(row, field[0].(string)), field[1]), badRecord(task))
		}
		must(item(row, "model_allowed") == true, badRecord(task))
		verdict, ok := item(object(item(row, "invalid")), "verdict").(string)
		must(ok && verdict == "valid", badRecord(task))
		must(reflect.DeepEqual(item(row, "solver_settings"), settings), badRecord(task))
		result := object(item(row, "score_result"))
		must(numEq(item(result, "exit_code"), 0), badRecord(task))
		must(item(result, "timed_out") == false, badRecord(task))
		number, ok := item(row, "score").(json.Number)
		must(ok, badRecord(task))
		score, ok := scoreValue(dir, spec)
		must(ok && equal(number, score), badRecord(task))
	}
	return Object{"sha256": expected, "source": item(manifest, "source"), "runs": runs, "response_models": models}, nil
}
