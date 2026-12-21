// Package qualification runs preflight checks and verifies their persisted evidence.
package qualification

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"harness-builder/internal/identity"
)

type object = map[string]any

type Request struct {
	Root      string            `json:"root"`
	Binding   object            `json:"binding"`
	Order     []string          `json:"order"`
	Tasks     []string          `json:"tasks"`
	Verifiers map[string]string `json:"verifiers"`
	Sides     map[string]string `json:"sides"`
}

type Result struct {
	Report object `json:"report"`
	Reason string `json:"reason"`
}

var taskName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func directory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

func readObject(path string) (object, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return nil, errors.New("invalid evidence file")
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	value, err := identity.Decode(raw)
	row, ok := value.(object)
	if err != nil || !ok {
		return nil, errors.New("invalid qualification record")
	}
	return row, nil
}

func progress(dest string, order []string) object {
	reported := 0
	var task, step any
	for _, id := range order {
		folder := filepath.Join(dest, id)
		if !directory(folder) {
			continue
		}
		task, step = id, nil
		for _, s := range []string{"version", "wrong", "replay", "nop", "oracle"} {
			if directory(filepath.Join(folder, s)) {
				step = s
				break
			}
		}
		info, err := os.Lstat(filepath.Join(folder, "result.json"))
		if err != nil || !info.Mode().IsRegular() {
			break
		}
		reported++
	}
	return object{"directory": dest, "reported": reported, "total": len(order), "last_task": task, "last_step": step}
}

// Python compares an integer with the exact binary value of a float. Do not
// round a large integer score to float64 when validating a replay.
func number(value any) *big.Rat {
	switch x := value.(type) {
	case int64:
		return new(big.Rat).SetInt64(x)
	case float64:
		return new(big.Rat).SetFloat64(x)
	}
	n, ok := value.(json.Number)
	if !ok {
		return nil
	}
	if strings.ContainsAny(string(n), "eE.") {
		f, err := n.Float64()
		if err != nil {
			return nil
		}
		return new(big.Rat).SetFloat64(f)
	}
	val, ok := new(big.Rat).SetString(string(n))
	if !ok {
		return nil
	}
	return val
}

func display(v any) string {
	if n, ok := v.(float64); ok {
		if b, err := identity.Canonical(n); err == nil {
			return string(b)
		}
	}
	if v == nil {
		return "None"
	}
	if b, ok := v.(bool); ok {
		if b {
			return "True"
		}
		return "False"
	}
	if n, ok := v.(json.Number); ok {
		raw, err := identity.Canonical(n)
		if err == nil {
			return string(raw)
		}
	}
	return fmt.Sprint(v)
}

func assess(row, sample object, path string) {
	expected := object{}
	for key, step := range map[string]string{"score": "reference", "empty_score": "nop", "wrong_score": "wrong"} {
		if v, ok := sample[key]; ok {
			expected[step] = v
		}
	}
	row["expected"] = expected
	if row["passed"] != true {
		return
	}
	fail := func(step, msg string) { row["passed"], row["step"], row["error"], row["log"] = false, step, msg, path }
	ref := number(row["reference"])
	for _, step := range []string{"reference", "nop", "replay", "wrong"} {
		if _, ok := sample["wrong"]; step == "wrong" && !ok {
			continue
		}
		value := row[step]
		want, ok := expected[step]
		if !ok {
			want = value
		}
		a, b := number(value), number(want)
		if a == nil || b == nil || a.Cmp(b) != 0 || ((step == "nop" || step == "wrong") && a.Cmp(ref) >= 0) || (step == "replay" && a.Cmp(ref) != 0) {
			fail(step, fmt.Sprintf("%s: expected %s, got %s", step, display(want), display(value)))
			return
		}
	}
	if row["product"] != "ok" {
		fail("product", "Product start was not verified")
	}
}

func checked(folder, id, side string, sample object) (object, error) {
	if !directory(folder) {
		return nil, errors.New("missing validation folder")
	}
	file := filepath.Join(folder, "result.json")
	row, err := readObject(file)
	if err != nil {
		return nil, err
	}
	return evaluate(row, folder, id, side, sample)
}

func evaluate(raw object, folder, id, side string, sample object) (object, error) {
	row := maps.Clone(raw)
	for _, k := range []string{"id", "side", "problems"} {
		if _, ok := row[k]; ok {
			return nil, errors.New("reserved result field")
		}
	}
	row["id"], row["side"], row["problems"] = id, side, []any{}
	assess(row, sample, filepath.Join(folder, "result.json"))
	return row, nil
}

func (r Request) validate() (string, map[string]bool, error) {
	invalid := errors.New("invalid qualification input")
	evaluation, ok := r.Binding["evaluation"].(string)
	if !ok || evaluation == "" {
		return "", nil, invalid
	}
	key, err := identity.Digest(r.Binding)
	if err != nil || !filepath.IsAbs(r.Root) || filepath.Clean(r.Root) != r.Root {
		return "", nil, invalid
	}
	checks, _ := r.Binding["checks"].(object)
	if len(r.Order) == 0 || len(checks) != len(r.Order) || len(r.Tasks) != len(r.Verifiers) {
		return "", nil, invalid
	}
	selected, all := map[string]bool{}, map[string]bool{}
	for _, id := range r.Tasks {
		if !taskName.MatchString(id) || all[id] || r.Verifiers[id] == "" || (r.Sides[id] != "practice" && r.Sides[id] != "exam") {
			return "", nil, invalid
		}
		all[id] = true
	}
	for _, id := range r.Order {
		if _, ok := checks[id].(object); !ok || !all[id] || selected[id] {
			return "", nil, invalid
		}
		selected[id] = true
	}
	return key, selected, nil
}

func (r Request) Read() Result {
	damaged := Result{Reason: "VALIDATION_DAMAGED"}
	key, selected, err := r.validate()
	if err != nil {
		return damaged
	}
	evaluation := r.Binding["evaluation"].(string)
	checks := r.Binding["checks"].(object)
	info, err := os.Lstat(r.Root)
	if errors.Is(err, os.ErrNotExist) {
		return Result{Reason: "VALIDATION_REQUIRED"}
	}
	if err != nil || !info.IsDir() {
		return damaged
	}
	pointer, err := readObject(filepath.Join(r.Root, key+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return Result{Reason: "VALIDATION_REQUIRED"}
	}
	name, _ := pointer["directory"].(string)
	if err != nil || !strings.HasPrefix(name, "validation-") || filepath.Base(name) != name {
		return damaged
	}
	dest := filepath.Join(r.Root, name)
	if !directory(dest) {
		return damaged
	}
	if pointer["complete"] != true {
		return Result{progress(dest, r.Order), "VALIDATION_INCOMPLETE"}
	}
	record, err := readObject(filepath.Join(dest, "summary.json"))
	if err != nil {
		return damaged
	}
	digest, err := identity.Digest(record)
	if err != nil || pointer["digest"] != digest || record["identity"] != key || record["evaluation_id"] != evaluation {
		return damaged
	}
	rows, ok := record["tasks"].([]any)
	if !ok || len(rows) != len(r.Order) {
		return damaged
	}
	covered, untested := []string{}, []string{}
	verified := map[string]bool{}
	for i, id := range r.Order {
		row, err := checked(filepath.Join(dest, id), id, r.Sides[id], checks[id].(object))
		if err != nil {
			return damaged
		}
		// The writer normalizes float exponents when it saves the host summary.
		// Compare canonical values, not the raw score tokens from the worker.
		expected, err := identity.Digest(rows[i])
		if err != nil {
			return damaged
		}
		if actual, err := identity.Digest(row); err != nil || actual != expected {
			return damaged
		}
		if row["passed"] == true {
			covered = append(covered, id)
			verified[r.Verifiers[id]] = true
		}
	}
	reason := ""
	for _, id := range r.Tasks {
		if !selected[id] {
			untested = append(untested, id)
		}
		if !verified[r.Verifiers[id]] {
			reason = "VALIDATION_COVERAGE"
		}
	}
	if len(covered) != len(rows) {
		reason = "VALIDATION_FAILED"
	}
	record["directory"], record["covered"], record["untested"] = dest, covered, untested
	return Result{record, reason}
}

func Control(in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	var r Session
	if err = decode(raw, &r); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(r.Read())
}
