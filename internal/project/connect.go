package project

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/configfile"
	"harness-builder/internal/window"
)

func (p *Project) Budget() Object {
	attempts := func(n int) Object { return Object{"runs": n, "max_runs": 2 * n} }
	run := Object{"seconds": p.Agent.HoursPerTask * 3600}
	for k, v := range p.Limits.RunBudget {
		run[k] = v
	}
	dev := Object{"seconds": p.Developer.Hours * 3600}
	if n := p.Developer.Requests; n > 0 {
		dev["requests"] = n
	}
	return Object{"check": Object{"runs": 1}, "baseline": attempts(len(p.Tasks.Practice)),
		"developer": dev,
		"per_run":   run, "parallel_runs": p.Limits.Parallel, "delivery_per_nomination": attempts(1),
		"exam": p.examBudget()}
}

var existsError = errors.New("PROJECT_EXISTS: connect never overwrites project.toml. Review it with plan.")

// Connect returns the original stdin bytes only when a different adapter is
// required. A refused native draft must never be retried with looser checks.
func Connect(root, given string, in io.Reader, apply bool) (Object, []byte, error) {
	return connect(context.Background(), root, given, in, apply, 0, false)
}

func ConnectUntil(ctx context.Context, root, given string, in io.Reader, apply bool, end int64) (Object, []byte, error) {
	return connect(ctx, root, given, in, apply, end, true)
}

func connect(ctx context.Context, root, given string, in io.Reader, apply bool, end int64, standalone bool) (Object, []byte, error) {
	if end != 0 && !window.Valid(end) {
		return nil, nil, errors.New("invalid project deadline")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	path := filepath.Join(root, "project.toml")
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if info != nil && (apply || info.Mode()&os.ModeSymlink != 0) {
		return nil, nil, existsError
	}
	raw, err := readDraft(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	p, text, err := parseProject(root, given, raw, end, standalone)
	if err != nil {
		return nil, nil, err
	}
	if p == nil {
		return nil, raw, nil
	}
	result := response()
	prefix := []string{"hb-host"}
	if given != "" {
		prefix = append(prefix, "--site", given)
	}
	if apply {
		if err = ctx.Err(); err != nil {
			return nil, nil, err
		}
		if window.Expired(end) {
			return nil, nil, context.DeadlineExceeded
		}
		if err = configfile.Create(path, text); err != nil {
			if errors.Is(err, os.ErrExist) {
				return nil, nil, existsError
			}
			return nil, nil, err
		}
		result["created"], result["site"] = true, p.Station.Path
		result["next_action"], result["next_command"] = "test_evaluation", append(prefix, "plan", "--test")
		if p.trial() {
			result["next_action"], result["next_command"] = "confirm_trial", append(prefix, "try", p.Tasks.Practice[0])
		}
		return result, nil, nil
	}
	result["program"] = p.Program()
	result["budget"] = p.Budget()
	result["split"] = Object{"practice": p.Tasks.Practice, "exam": p.ExamTasks()}
	result["scoring"] = p.Scoring()
	result["next_action"], result["next_command"] = "confirm_inputs", append(prefix, "connect", "--apply")
	if info != nil {
		result["next_command"] = append(prefix, "plan")
	}
	return result, nil, nil
}

// A pipe may remain open without ever delivering EOF. Only the reader may
// outlive cancellation; parsing and project publication stay on the caller.
func readDraft(ctx context.Context, in io.Reader) ([]byte, error) {
	if ctx.Done() == nil {
		return io.ReadAll(in)
	}
	type read struct {
		raw []byte
		err error
	}
	done := make(chan read, 1)
	go func() { data, err := io.ReadAll(in); done <- read{data, err} }()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		return r.raw, r.err
	}
}

func (p *Project) Program() Object {
	editable := p.Agent.Editable
	if p.FileProgram() {
		positions := []any{}
		for i, arg := range p.Agent.Command {
			if i > 0 && strings.Contains(arg, "{harness}") {
				positions = append(positions, i)
			}
		}
		return Object{"entry": filepath.Join(p.Agent.Runtime, p.Agent.Command[0]), "editable": editable, "artifact": p.Evaluation.Artifact, "harness_args": positions}
	}
	if p.Agent.Product != "" {
		return Object{"product": p.Agent.Product, "editable": editable, "artifact": p.Evaluation.Artifact, "harness_args": []any{}}
	}
	sp := p.SolverProduct()
	if editable[0] == "@task" && (p.Agent.Runtime == "@portable" || sp != "") {
		editable = []string{"task.md"}
	}
	field := p.Evaluation.Field
	if field == "" {
		field = "score"
	}
	row := Object{"entry": p.Agent.Runtime, "editable": editable, "artifact": p.Evaluation.Artifact, "harness_args": []any{}, "mode": p.Mode, "dependencies": append([]string{}, p.Agent.Files...), "score_field": field}
	if p.Agent.Runtime == "@portable" {
		row["product"] = "portable"
	} else if sp != "" {
		row["product"] = sp
	} else {
		positions := []any{}
		for i, arg := range p.ProgramArgs() {
			if arg == "{harness}" || arg == "{prompt}" {
				positions = append(positions, i+1)
			}
		}
		row["harness_args"] = positions
		if p.Agent.Args != nil {
			row["args"] = p.Agent.Args
		}
	}
	return row
}

func (p *Project) Scoring() Object {
	grader := p.Evaluation.Rule
	if p.PackageProject() {
		grader = p.Evaluation.Command[0]
		if grader == "python3" {
			grader = p.Evaluation.Command[1]
		}
		grader = filepath.Join("grading", grader)
	}
	return Object{"aggregate": "mean", "failure_score": 0, "invalid_reruns": 1, "direction": "higher", "rule": p.Evaluation.Rule, "grader": grader}
}
