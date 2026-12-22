package plan

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/scenario"
)

func readJSON(path string, v any) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	raw := make([]byte, 0, 4096)
	buf := make([]byte, 4096)
	for {
		n, err := f.Read(buf)
		raw = append(raw, buf[:n]...)
		if err != nil {
			break
		}
		if len(raw) > 64<<20 {
			return errors.New("record too large")
		}
	}
	decoded, err := identity.Decode(raw)
	if err != nil {
		return err
	}
	again, err := json.Marshal(decoded)
	if err != nil {
		return err
	}
	if obj, ok := v.(*Object); ok {
		o, ok := decoded.(Object)
		if !ok {
			return errors.New("expected a JSON object")
		}
		*obj = o
		return nil
	}
	return json.Unmarshal(again, v)
}

func copyTree(src, dest string) error {
	return filepath.WalkDir(src, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if e.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		return copyFile(path, target)
	})
}

// TestScenario scores the declared known submissions privately, like the
// original `plan --test` for explicit scenarios. No model is used.
func (p *Plan) TestScenario(ctx context.Context) error {
	if p.Scenario == nil || p.Inputs == nil {
		return errors.New("expected a resolved explicit scenario")
	}
	sc := p.Scenario
	raw, err := readEvaluation(filepath.Join(sc.Root, "evaluation.toml"))
	if err != nil {
		return err
	}
	samples := p.Inputs["checks"].(Object)
	key, err := p.qualificationKey(samples)
	if err != nil {
		return err
	}
	evidence := ScenarioQualification(sc.Root)
	if info, err := os.Lstat(evidence); err == nil && !info.IsDir() {
		return errors.New("Private validation directory must not be a symlink")
	}
	if err = os.MkdirAll(evidence, 0700); err != nil {
		return err
	}
	marker := filepath.Join(evidence, key+".json")
	if err = writeJSON(marker, Object{"complete": false}); err != nil {
		return err
	}
	token := make([]byte, 16)
	if _, err = rand.Read(token); err != nil {
		return err
	}
	dest := filepath.Join(evidence, hex.EncodeToString(token))
	if err = os.Mkdir(dest, 0700); err != nil {
		return err
	}
	source, err := identity.Tree(sc.Root)
	if err != nil {
		return err
	}
	snapshot := filepath.Join(dest, "scenario")
	if err = copyTree(sc.Root, snapshot); err != nil {
		return err
	}
	if got, err := identity.Tree(snapshot); err != nil || got != source {
		return errors.New("Scenario changed while creating qualification snapshot")
	}
	copyScene, err := scenario.Load(snapshot)
	if err != nil {
		return err
	}
	checks := raw["checks"].(map[string]any)
	rows := []any{}
	for _, tid := range p.Summary["checks"].([]string) {
		row, err := scoreSamples(ctx, copyScene, tid, checks[tid].(map[string]any), samples[tid].(Object), filepath.Join(dest, tid))
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	if a, err := identity.Tree(snapshot); err != nil || a != source {
		return errors.New("Scenario changed during qualification")
	}
	if b, err := identity.Tree(sc.Root); err != nil || b != source {
		return errors.New("Scenario changed during qualification")
	}
	record := Object{"directory": dest, "tasks": rows, "identity": key}
	digest, err := identity.Digest(record)
	if err != nil {
		return err
	}
	if err = writeJSON(filepath.Join(dest, "summary.json"), record); err != nil {
		return err
	}
	if err = writeJSON(marker, Object{"complete": true, "directory": filepath.Base(dest), "digest": digest}); err != nil {
		return err
	}
	again, err := ResolveScenario(sc.Root, p.StateDir, p.Executable, p.Method, p.ScenarioScope)
	if err != nil {
		return err
	}
	*p = *again
	return nil
}

func writeJSON(path string, data Object) error {
	raw, err := identity.Canonical(data)
	if err != nil {
		return err
	}
	return configfile.Replace(path, append(raw, '\n'))
}

func scoreSamples(ctx context.Context, sc *scenario.Scenario, tid string, raw map[string]any, sample Object, work string) (Object, error) {
	side := "exam"
	for _, id := range sc.Practice {
		if id == tid {
			side = "practice"
		}
	}
	expected := Object{}
	for k, step := range map[string]string{"score": "reference", "empty_score": "nop", "wrong_score": "wrong"} {
		if v, ok := sample[k]; ok {
			expected[step] = v
		}
	}
	row := Object{"id": tid, "side": side, "problems": []any{}, "passed": true, "expected": expected}
	empty := filepath.Join(work, "empty")
	if err := os.MkdirAll(empty, 0700); err != nil {
		return nil, err
	}
	limit, _ := number(sc.Limits["score_seconds"])
	var reference float64
	for _, step := range []struct{ name, key string }{{"reference", "reference"}, {"nop", ""}, {"replay", "reference"}, {"wrong", "wrong"}} {
		product := empty
		if step.key != "" {
			name, ok := raw[step.key].(string)
			if !ok {
				continue
			}
			product = filepath.Join(sc.Root, name)
		}
		folder := filepath.Join(work, step.name)
		opts := scenario.ScoreOptions{Context: ctx, PrivateOut: filepath.Join(folder, "private")}
		if limit > 0 {
			opts.Timeout = scenario.Seconds(limit)
		}
		result, err := sc.Score(tid, product, filepath.Join(folder, "score"), folder, opts)
		if err != nil {
			return nil, err
		}
		value, ok := sc.ScoreValue(filepath.Join(folder, "score"))
		if ok {
			row[step.name] = value
		} else {
			row[step.name] = nil
		}
		want, hasWant := expected[step.name].(float64)
		if step.name == "replay" {
			want, hasWant = reference, true
		}
		exit := -1
		if result.ExitCode != nil {
			exit = *result.ExitCode
		}
		bad := exit != 0 || result.TimedOut || !ok || hasWant && value != want ||
			(step.name == "nop" || step.name == "wrong") && value >= reference
		if step.name == "reference" {
			reference = value
		}
		if bad {
			row["passed"], row["step"] = false, step.name
			row["error"] = fmt.Sprintf("%s: unexpected score %v; check the known submission", step.name, row[step.name])
			break
		}
	}
	return row, nil
}
