package taskcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"harness-builder/internal/plan"
	"harness-builder/internal/qualification"
)

// Steps are the qualification results shown per task, in order.
var Steps = []string{"reference", "nop", "replay", "wrong", "product"}

// Options are the tasks check --run settings. Score is the raw --score text.
type Options struct {
	Out, Reference, Wrong string
	Score                 *string
	Now                   func() time.Time
}

// Row is one task: id, side, problems and, after a run, its results.
type Row = Object

func productDir(given, flag string) (string, error) {
	path, err := filepath.Abs(given)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if info, err := os.Stat(filepath.Join(path, "artifacts")); err != nil || !info.IsDir() {
		return "", refuse("%s %s: no artifacts/ folder in it; give a product folder that holds the handed-in outputs under artifacts/", flag, path)
	}
	return path, nil
}

func problems(row Row) []string {
	list, _ := row["problems"].([]string)
	return list
}

func addProblem(row Row, msg string) { row["problems"] = append(problems(row), msg) }

// Prepared holds the validated run settings.
type Prepared struct {
	Out, Reference, Wrong string
	Score                 json.Number
}

func taskRoots(p *plan.Plan) []string {
	var roots []string
	for _, rel := range []string{p.Project.Tasks.Path, p.Project.Tasks.Labels} {
		if rel == "" {
			continue
		}
		if !filepath.IsAbs(rel) {
			rel = filepath.Join(p.Project.Root, rel)
		}
		if abs, err := filepath.Abs(rel); err == nil {
			roots = append(roots, abs)
		}
	}
	return roots
}

// Prepare refuses at once what would make the run test something else and
// creates the results folder, as the original tasks check --run did.
func Prepare(p *plan.Plan, rows []Row, o Options) (*Prepared, error) {
	scene := Scenario(p)
	if IsGenerated(scene) {
		var ids []string
		for _, row := range rows {
			if len(problems(row)) == 0 {
				ids = append(ids, row["id"].(string))
			}
		}
		if err := RequireCurrent(p, scene, ids); err != nil {
			return nil, err
		}
	}
	r := &Prepared{}
	if o.Reference != "" || o.Score != nil {
		if o.Reference == "" || o.Score == nil {
			return nil, refuse("give --reference DIR and --score N together")
		}
		if len(rows) != 1 {
			return nil, refuse("--reference and --score are for one task; name exactly one TASK")
		}
		id := rows[0]["id"].(string)
		if _, configured := p.Layout.Checks[id]; configured {
			return nil, refuse("task %s has its own reference sample ([evaluation] checks or answers in project.toml); leave out --reference and --score", id)
		}
		var err error
		if r.Reference, err = productDir(o.Reference, "--reference"); err != nil {
			return nil, err
		}
		value, err := strconv.ParseFloat(*o.Score, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, refuse("--score %s: give the score this product is known to get", *o.Score)
		}
		r.Score = json.Number(strconv.FormatFloat(value, 'g', -1, 64))
	} else {
		for _, row := range rows {
			if _, configured := p.Layout.Checks[row["id"].(string)]; !configured && len(problems(row)) == 0 {
				addProblem(row, "not run: this task has no reference sample; check this task alone with --run --reference DIR --score N")
			}
		}
	}
	if o.Wrong != "" {
		if len(rows) != 1 {
			return nil, refuse("--wrong is for one task; name exactly one TASK")
		}
		var err error
		if r.Wrong, err = productDir(o.Wrong, "--wrong"); err != nil {
			return nil, err
		}
		if len(problems(rows[0])) == 0 {
			artifact := p.Project.Evaluation.Artifact
			if _, err := os.Stat(filepath.Join(r.Wrong, "artifacts", "work", artifact)); err != nil {
				return nil, refuse("--wrong %s: missing declared output /work/%s at artifacts/work/%s", r.Wrong, artifact, artifact)
			}
		}
	}
	out := o.Out
	if out == "" {
		now := time.Now
		if o.Now != nil {
			now = o.Now
		}
		stamp := now().UTC().Format("20060102T150405Z")
		base := filepath.Join(p.Project.Root, "task-check", stamp)
		out = base
		for n := 2; ; n++ {
			entries, err := os.ReadDir(out)
			if err != nil || len(entries) == 0 {
				break
			}
			out = fmt.Sprintf("%s-%d", base, n)
		}
	}
	out, err := filepath.Abs(out)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(out); err == nil {
		out = resolved
	}
	apart := [][2]string{{"the task check results", out}}
	if r.Wrong != "" {
		if overlap(r.Wrong, out) {
			return nil, refuse("--wrong %s and --out %s overlap; keep them apart", r.Wrong, out)
		}
		for _, root := range taskRoots(p) {
			if overlap(r.Wrong, root) {
				return nil, refuse("--wrong %s overlaps task folder %s; keep wrong samples outside tasks/", r.Wrong, root)
			}
		}
		apart = append(apart, [2]string{"the wrong sample", r.Wrong})
	}
	// The results hold the reference outputs of exam tasks.
	if err = CheckMaterials(p.Project, apart); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(out, 0700); err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(out); err != nil {
		return nil, err
	} else if len(entries) > 0 {
		return nil, refuse("%s is not empty; give --out a new or empty folder", out)
	}
	r.Out = out
	return r, nil
}

func copyProduct(src, dest string) error {
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	return os.CopyFS(dest, os.DirFS(src))
}

func readResult(path string) (Object, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var row Object
	if err = dec.Decode(&row); err != nil {
		return nil, err
	}
	return row, nil
}

// OK reports whether a row has no problems and did not fail.
func OK(row Row) bool { return len(problems(row)) == 0 && row["passed"] != false }

// Run qualifies every row without problems in a freshly staged scenario and
// rewrites summary.json after each task. emit receives each finished row.
func Run(ctx context.Context, p *plan.Plan, rows []Row, r *Prepared, emit func(Row)) error {
	if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return errors.New("Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	started := time.Now().UTC().Format("2006-01-02T15:04:05-07:00")
	summary := Object{"project": filepath.Join(p.Project.Root, "project.toml"), "scenario": nil, "started": started,
		"reference": nil, "wrong": nil}
	if scene := Scenario(p); IsGenerated(scene) {
		summary["scenario"] = scene
	}
	if r.Reference != "" {
		summary["reference"] = r.Reference
	}
	if r.Wrong != "" {
		summary["wrong"] = r.Wrong
	}
	var scene string
	for i, row := range rows {
		if len(problems(row)) == 0 {
			if scene == "" {
				scratch, err := os.MkdirTemp("", "hb-task-check-")
				if err != nil {
					return err
				}
				defer os.RemoveAll(scratch)
				if scene, err = p.StageScenario(ctx, scratch); err != nil {
					return err
				}
			}
			if err := runOne(ctx, p, scene, r, row); err != nil {
				return err
			}
		}
		done := []any{}
		for _, prior := range rows[:i+1] {
			entry := Object{}
			for k, v := range prior {
				entry[k] = v
			}
			entry["ok"] = OK(prior)
			done = append(done, entry)
		}
		summary["tasks"] = done
		raw, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(r.Out, "summary.json"), append(raw, '\n'), 0600); err != nil {
			return err
		}
		if emit != nil {
			emit(row)
		}
	}
	return nil
}

func runOne(ctx context.Context, p *plan.Plan, scene string, r *Prepared, row Row) error {
	id, side := row["id"].(string), row["side"].(string)
	private := filepath.Join(scene, "private", id)
	sample := Object{}
	if configured, ok := p.Layout.Checks[id].(Object); ok {
		for k, v := range configured {
			sample[k] = v
		}
	}
	if r.Reference != "" {
		sample = Object{"score": r.Score}
		if err := copyProduct(r.Reference, filepath.Join(private, "reference")); err != nil {
			return err
		}
		// No configured wrong sample: score an empty folder and drop the step.
		if err := os.MkdirAll(filepath.Join(private, "wrong"), 0700); err != nil {
			return err
		}
	}
	if r.Wrong != "" {
		delete(sample, "wrong_score")
		sample["wrong"] = r.Wrong
		if err := copyProduct(r.Wrong, filepath.Join(private, "wrong")); err != nil {
			return err
		}
	}
	folder := filepath.Join(r.Out, id)
	runErr := p.QualifyStaged(ctx, scene, r.Out, id)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	raw, err := readResult(filepath.Join(folder, "result.json"))
	if err != nil {
		msg := "qualification worker exited without a result"
		if runErr != nil {
			msg += ": " + runErr.Error()
		}
		raw = Object{"passed": false, "step": "start", "error": msg, "log": filepath.Join(folder, "qualify.stderr")}
	}
	if _, used := sample["wrong"]; !used {
		delete(raw, "wrong")
	}
	judged, err := qualification.Evaluate(raw, folder, id, side, sample)
	if err != nil {
		return err
	}
	for k, v := range judged {
		row[k] = v
	}
	// Without a stated score the empty and wrong submissions only have to stay
	// below the reference; say so in the original words.
	if step, _ := row["step"].(string); row["passed"] == false && (step == "nop" && sample["empty_score"] == nil || step == "wrong" && sample["wrong_score"] == nil) {
		what := map[string]string{"nop": "the empty submission", "wrong": "the wrong sample"}[step]
		row["error"] = fmt.Sprintf("%s scored %s, not below the reference score %s", what, display(row[step]), display(row["reference"]))
		row["log"] = filepath.Join(folder, "result.json")
	}
	row["problems"] = []string{}
	if r.Reference != "" {
		row["saved_reference"] = r.Reference
	}
	if r.Wrong != "" {
		row["wrong_product"] = r.Wrong
	}
	return nil
}

func display(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	}
	return fmt.Sprint(v)
}

// Line formats one row like the original tasks check output.
func Line(row Row, width int, out string) string {
	var scores []string
	for _, k := range Steps {
		if v, ok := row[k]; ok {
			scores = append(scores, k+" "+display(v))
		}
	}
	detail := strings.Join(scores, "  ")
	if list := problems(row); len(list) > 0 {
		detail = strings.Join(list, "; ")
	} else if row["passed"] == false {
		msg := strings.Join(strings.Fields(display(row["error"])), " ")
		if len(msg) > 200 {
			msg = msg[:197] + "..."
		}
		log := display(row["log"])
		if out != "" {
			if rel, err := filepath.Rel(out, log); err == nil && filepath.IsLocal(rel) {
				log = rel
			}
		}
		detail = strings.TrimLeft(fmt.Sprintf("%s  failed at %s: %s (see %s)", detail, display(row["step"]), msg, log), " ")
	}
	status := "PROBLEM"
	if OK(row) {
		status = "ok"
	}
	return strings.TrimRight(fmt.Sprintf("%-9s%-10s%-*s%s", status, row["side"], width+2, row["id"], detail), " ")
}
