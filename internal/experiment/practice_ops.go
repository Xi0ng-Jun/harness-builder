package experiment

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
)

func (d *developer) practiceHistory() (*practiceLog, error) {
	p := &practiceLog{index: map[string]int{}, hashes: map[string]string{}}
	err := d.history(func(kind string, seq int, data Object) error {
		p.observe(kind, seq, data, d.Plan.Session.Sides)
		return nil
	})
	return p, err
}

func (d *developer) feedback(row Object, version string) (Object, error) {
	if d.Plan.Method["name"] == "research-v2" && version != "v0" {
		p, err := d.practiceHistory()
		if err != nil {
			return nil, err
		}
		row["practice_review"] = p.review(d.Plan.Project.Tasks.Practice, version)
	}
	return row, nil
}

func pageNumber(value any) int {
	switch v := value.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case int:
		return v
	}
	return -1
}

func (d *developer) historyPage(op string, args Object) (Object, error) {
	method := d.Plan.Method["name"]
	if method != "research-v2" && !(op == "history" && method == "research-v1") {
		return nil, errors.New("operation unavailable for this method")
	}
	offset, limit := 0, 20
	for key, value := range args {
		switch key {
		case "offset":
			offset = pageNumber(value)
		case "limit":
			limit = pageNumber(value)
		case "task":
		case "version":
			if op != "history" {
				return nil, errors.New("unsupported prediction filter")
			}
		default:
			return nil, errors.New("unknown history filter")
		}
	}
	if offset < 0 || limit < 1 || limit > 100 {
		return nil, errors.New("Use offset >= 0 and limit 1..100")
	}
	task := practiceText(args, "task")
	if (op == "history" || args["task"] != nil) && d.Plan.Session.Sides[task] != "practice" {
		return nil, errors.New("unknown practice task")
	}
	p, err := d.practiceHistory()
	if err != nil {
		return nil, err
	}
	rows := []any{}
	if op == "predictions" {
		for _, entry := range p.predictions.ordered() {
			if task == "" || entry.row["task"] == task {
				rows = append(rows, entry.row)
			}
		}
	} else {
		version := practiceText(args, "version")
		if args["version"] != nil {
			if !versionName.MatchString(version) || p.hashes[version] == "" {
				return nil, errors.New("expected a saved version")
			}
			if hash, err := d.candidate(d.versionPath(version)); err != nil || hash != p.hashes[version] {
				return nil, errors.New("saved version changed")
			}
		}
		for _, row := range p.rows {
			if row["task"] != task || version != "" && row["version"] != version {
				continue
			}
			invalid, _ := row["invalid"].(Object)
			item := Object{"path": filepath.Join(d.State, "dev/runs", practiceText(row, "run")), "verdict": invalid["verdict"]}
			for _, key := range []string{"run", "version", "task", "pool", "status", "score", "condition_id", "run_seconds", "shortened", "imported"} {
				item[key] = row[key]
			}
			rows = append(rows, item)
		}
	}
	start := min(offset, len(rows))
	end := min(start+limit, len(rows))
	var next any
	if end < len(rows) {
		next = end
	}
	return Object{"rows": rows[start:end], "next_offset": next}, nil
}

func (d *developer) openProduct(rel string) (*os.Root, error) {
	if !filepath.IsLocal(rel) || d.workspace == "" {
		return nil, errors.New("product must be relative to the workspace")
	}
	path := filepath.Join(d.workspace, rel)
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return nil, errors.New("expected an unlinked product directory")
	}
	workspace, err := os.OpenRoot(d.workspace)
	if err != nil {
		return nil, err
	}
	defer workspace.Close()
	root, err := workspace.OpenRoot(filepath.Clean(rel))
	if err != nil {
		return nil, err
	}
	if err := validateCandidateFiles(root.FS()); err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

type preparedProbe struct {
	task         string
	expect       Object
	stageDir     string
	stageProduct string
	hash         string
}

func (p *preparedProbe) cleanup() {
	if p != nil && p.stageDir != "" {
		_ = os.RemoveAll(p.stageDir)
		p.stageDir = ""
	}
}

func (d *developer) prepareProbe(args Object) (*preparedProbe, error) {
	for key := range args {
		if !slices.Contains([]string{"task", "submission", "product", "expect"}, key) {
			return nil, errors.New("unexpected scoring option")
		}
	}
	task := practiceText(args, "task")
	_, inline := args["submission"]
	_, directory := args["product"]
	text, textOK := args["submission"].(string)
	rel, pathOK := args["product"].(string)
	if d.Plan.Session.Sides[task] != "practice" || inline == directory || !(textOK || pathOK) {
		return nil, errors.New("expected a practice task and either submission text or a product directory")
	}
	expect, err := d.expectation(args)
	if err != nil {
		return nil, err
	}
	var source *os.Root
	if directory {
		source, err = d.openProduct(rel)
		if err != nil {
			return nil, err
		}
		defer source.Close()
	}
	stageDir, err := os.MkdirTemp(d.State, ".score-stage-")
	if err != nil {
		return nil, err
	}
	p := &preparedProbe{
		task:         task,
		expect:       expect,
		stageDir:     stageDir,
		stageProduct: filepath.Join(stageDir, "product"),
	}
	ok := false
	defer func() {
		if !ok {
			p.cleanup()
		}
	}()
	if directory {
		if err = os.CopyFS(p.stageProduct, source.FS()); err != nil {
			return nil, err
		}
	} else if d.Plan != nil && d.Plan.IsBenchmark() {
		pack := d.Plan.Project.Pack
		if pack == nil || pack.Manifest == nil || pack.Manifest.Submission.Kind != "file" || len(pack.Manifest.Submission.Paths) != 1 {
			return nil, errors.New("inline submission score probe requires submission.kind = \"file\" with a single path; pass a directory to hb score instead")
		}
		rel := filepath.Clean(pack.Manifest.Submission.Paths[0])
		if err := os.MkdirAll(filepath.Join(p.stageProduct, filepath.Dir(rel)), 0o700); err != nil {
			return nil, err
		}
		if err := configfile.Create(filepath.Join(p.stageProduct, rel), []byte(text)); err != nil {
			return nil, err
		}
	} else {
		work, err := ensure(stageDir, "product/artifacts/work")
		if err != nil {
			return nil, err
		}
		if err = configfile.Create(filepath.Join(work, d.Plan.Project.Evaluation.Artifact), []byte(text)); err != nil {
			return nil, err
		}
	}
	p.hash, err = identity.Tree(p.stageProduct)
	if err != nil {
		return nil, err
	}
	ok = true
	return p, nil
}

func (d *developer) executeProbe(p *preparedProbe) (Object, error) {
	dir, err := allocate(d.State, "dev/scores", "s")
	if err != nil {
		return nil, err
	}
	product := filepath.Join(dir, "product")
	if err = os.Rename(p.stageProduct, product); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	p.cleanup()
	base := Object{"area": "dev", "task": p.task, "score": filepath.Base(dir), "source": product, "product_hash": p.hash}
	if p.expect != nil {
		base["prediction"] = Object{"expect": p.expect}
	}
	if err = d.begin(event{"score_started", base}); err != nil {
		return nil, err
	}
	result, err := d.score(d.ctx, dir, p.task, product)
	if err != nil {
		base["error"] = err.Error()
		return nil, errors.Join(err, seal(dir), d.append(event{"score_aborted", base}))
	}
	record := maps.Clone(base)
	record["score_result"] = result
	// The ledger uses "score" for the probe ID, unlike a solver run.
	if succeeded(result) {
		record["score_value"] = d.scored(dir)
	}
	if p.expect != nil {
		record["prediction"] = observePrediction(d.scorePath(dir), record, p.expect)
	}
	if err = store(filepath.Join(dir, "record.json"), record); err != nil {
		return nil, err
	}
	if err = seal(dir); err != nil {
		return nil, err
	}
	if err = d.append(event{"score_finished", record}); err != nil {
		return nil, err
	}
	return d.practiceResponse(record, dir, "score_dir")
}

// A product probe uses the exact same grading contract, but never executes a
// solver or contributes a run to version comparisons.
func (d *developer) probe(args Object) (Object, error) {
	p, err := d.prepareProbe(args)
	if err != nil {
		return nil, err
	}
	defer p.cleanup()
	return d.executeProbe(p)
}

func (d *developer) practiceResponse(record Object, dir, key string) (Object, error) {
	scores := Object{}
	path := d.scorePath(dir)
	raw, err := os.ReadFile(path)
	if err == nil {
		rel, err := filepath.Rel(filepath.Join(dir, "score"), path)
		if err != nil {
			return nil, err
		}
		scores[rel] = string(raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return Object{"record": record, key: dir, "score_output": scores}, nil
}

const inlineBytes = 16384

func clipText(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := string(raw)
	if len(s) <= inlineBytes {
		return s
	}
	return s[:inlineBytes] + fmt.Sprintf("\n[... %d more characters in the file]", len(s)-inlineBytes)
}

func (d *developer) enterOp(args Object) (Object, error) {
	for key := range args {
		if !slices.Contains([]string{"task", "command", "work"}, key) {
			return nil, errors.New("unexpected enter option")
		}
	}
	task := practiceText(args, "task")
	if d.Plan.Session.Sides[task] != "practice" {
		return nil, errors.New("expected a practice task")
	}
	var command []string
	switch raw := args["command"].(type) {
	case []string:
		command = slices.Clone(raw)
	case []any:
		for _, item := range raw {
			s, ok := item.(string)
			if !ok {
				return nil, errors.New("command must be a non-empty list of strings")
			}
			command = append(command, s)
		}
	default:
		return nil, errors.New("command must be a non-empty list of strings")
	}
	if len(command) == 0 {
		return nil, errors.New("command must be a non-empty list of strings")
	}
	rel := filepath.Join("enter", task)
	if w, ok := args["work"].(string); ok && w != "" {
		rel = w
	} else if args["work"] != nil {
		return nil, errors.New("work must be relative to the workspace")
	}
	if filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return nil, errors.New("work path leaves the workspace")
	}
	cleanRel := filepath.Clean(rel)
	if strings.HasPrefix(cleanRel, "..") {
		return nil, errors.New("work path leaves the workspace")
	}
	work, err := ensure(d.workspace, cleanRel)
	if err != nil {
		return nil, err
	}
	dir, err := allocate(d.State, "dev/enters", "e")
	if err != nil {
		return nil, err
	}
	cmdAny := make([]any, len(command))
	for i, c := range command {
		cmdAny[i] = c
	}
	data := Object{"area": "dev", "enter": filepath.Base(dir), "task": task, "command": cmdAny, "work": work}
	if err = d.begin(event{"enter_started", data}); err != nil {
		return nil, err
	}
	result, err := d.worker(d.ctx, dir, "enter", task, d.Plan.Project.Limits.EnterSeconds, []string{"HB_WORK=" + work}, command...)
	if err != nil {
		data["error"] = err.Error()
		return nil, errors.Join(err, seal(dir), d.append(event{"enter_aborted", data}))
	}
	data["enter_result"] = result
	if err = store(filepath.Join(dir, "record.json"), data); err != nil {
		return nil, err
	}
	if err = seal(dir); err != nil {
		return nil, err
	}
	if err = d.append(event{"enter_finished", data}); err != nil {
		return nil, err
	}
	return Object{
		"record":    data,
		"exit_code": result["exit_code"],
		"timed_out": result["timed_out"],
		"stdout":    clipText(filepath.Join(dir, "enter.stdout")),
		"stderr":    clipText(filepath.Join(dir, "enter.stderr")),
		"enter_dir": dir,
	}, nil
}
