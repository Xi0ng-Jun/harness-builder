// Package plan builds static-engine approval inputs from an explicit file
// project. It does not invoke a product, initialize an experiment or use a key.
package plan

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"harness-builder/internal/examproto"
	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/products"
	"harness-builder/internal/project"
	"harness-builder/internal/qualification"
	"harness-builder/internal/scenario"
	"harness-builder/internal/site"
	"harness-builder/internal/window"
)

type Object = project.Object

type Plan struct {
	Project                             *project.Project
	Layout                              *project.TaskLayout
	Session                             qualification.Session
	Method, Evaluation, Inputs, Summary Object
	ID, Executable                      string
	editable, runtime                   *projection
	Experiment                          Object
	studyBase                           *Plan
	// Scenario is set for an explicit --scenario DIR --state DIR plan. The
	// same experiment engine runs it from StateDir/frozen/scenario.
	Scenario        *scenario.Scenario
	StateDir        string
	ScenarioScope   ScenarioScope
	scenarioFolders []string
	assetOpts       *AssetOptions
	resolvedAssets  *resolvedAssets
	restoredAssets  Object
}

const TaskPrompt = "Follow the task described in input.txt.\n"

func textHash(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func Manifest(name string) string { return "File program. Editable paths: " + name + "\n" }

func materialPaths(p *project.Project) []string {
	var paths []string
	seen := map[string]bool{}
	for _, path := range p.Materials.Paths {
		path = p.MaterialPath(path)
		if seen[path] {
			continue
		}
		seen[path] = true
		paths = append(paths, path)
	}
	return paths
}

func materials(p *project.Project) ([]any, []any, error) {
	hashes, files := []any{}, []any{}
	for _, path := range materialPaths(p) {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, nil, err
		}
		var hash string
		if info.IsDir() {
			hash, err = identity.Tree(path)
		} else {
			sum, e := identity.File(path)
			if e != nil {
				return nil, nil, e
			}
			hash, err = identity.ProjectedTree(map[string]identity.FileEntry{info.Name(): {Digest: sum, Executable: info.Mode()&0111 != 0}})
		}
		if err != nil {
			return nil, nil, err
		}
		hashes = append(hashes, hash)
		file := Object{"hash": hash, "name": info.Name()}
		if state, version, ok := knowledge.Source(path); ok {
			source, err := knowledge.Inspect(state, version)
			if err != nil || source["hash"] != hash {
				return nil, nil, errors.New("experience changed during planning")
			}
			file["version"], file["record"] = version, source["record"]
		}
		files = append(files, file)
	}
	return hashes, files, nil
}

func Resolve(root, given string, method Object) (*Plan, error) {
	p, err := project.Load(root, given)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errors.New("unsupported project configuration; see hb-host guide")
	}
	return ResolveDraft(p, method)
}

// ResolveDraft binds the same inputs before and after exclusive project creation.
func ResolveDraft(p *project.Project, method Object) (*Plan, error) {
	if _, err := os.Lstat(filepath.Join(p.Root, "state")); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("existing state requires its original engine")
	}
	plan, err := resolveProject(p, method)
	if err != nil {
		return nil, err
	}
	if p.Deadline != 0 {
		plan.Inputs["deadline"] = p.Deadline
		plan.ID, err = identity.Digest(plan.Inputs)
		if err != nil {
			return nil, err
		}
		plan.Summary["deadline"], plan.Summary["plan_id"] = window.Text(p.Deadline), plan.ID
	}
	return plan, nil
}

func resolveProject(p *project.Project, method Object) (*Plan, error) {
	if method["name"] != p.Developer.Method {
		return nil, errors.New("PLAN_CHANGED: developer method changed")
	}
	if p.IsBenchmark() {
		return resolveBenchmark(p, method)
	}
	root := p.Root
	layout, err := p.Layout()
	if err != nil {
		return nil, err
	}
	editable, err := projectFiles(p, false)
	if err != nil {
		return nil, err
	}
	initial := editable.hash
	hashes, files, err := materials(p)
	if err != nil {
		return nil, err
	}
	host := site.Host()
	exe := host["executable"].(string)
	binary, err := identity.File(exe)
	if err != nil {
		return nil, err
	}
	engine, err := identity.Digest(Object{"native_sha256": binary, "host": host})
	if err != nil {
		return nil, err
	}
	rule, err := identity.File(filepath.Join(root, p.Evaluation.Rule))
	if err != nil {
		return nil, err
	}
	adapter := Object{}
	for _, key := range []string{"backend", "reserve_seconds", "stop_grace_seconds", "gateway_wait_share_max"} {
		if v, ok := p.Station.Raw[key]; ok {
			adapter[key] = v
		}
	}
	groups := Object{}
	all, order, skipped := []string{}, []string{}, []string{}
	sides, verifiers := map[string]string{}, map[string]string{}
	samples := Object{}
	for _, item := range p.Cases {
		id := item.ID
		group := item.Group
		if group == "" {
			group = id
		}
		groups[id] = group
		all = append(all, id)
		sides[id] = item.Side
		verifiers[id] = layout.Tasks[id].(Object)["verifier"].(string)
		check, ok := layout.Checks[id].(Object)
		if !ok {
			skipped = append(skipped, id)
			continue
		}
		order = append(order, id)
		digest, err := identity.Digest(check)
		if err != nil {
			return nil, err
		}
		samples[id] = Object{"digest": digest, "expected": Object{"reference": check["score"], "wrong": check["wrong_score"], "nop": check["empty_score"]}}
	}
	split := Object{"practice": p.Tasks.Practice, "exam": p.ExamTasks()}
	grading := Object{"aggregate": "mean", "failure_score": 0, "invalid_reruns": 1}
	evaluation := Object{"rule": rule, "direction": "higher", "tasks": layout.Tasks, "options": Object{}, "split": split, "groups": groups, "catalog": nil, "adapter": adapter, "grading": grading, "score_seconds": p.Limits.ScoreSeconds, "engine": engine}
	eid, err := identity.Digest(evaluation)
	if err != nil {
		return nil, err
	}
	exam := maps.Clone(grading)
	exam["repeats"], exam["uses"], exam["without_model"], exam["compare"] = p.Exam.Repeats, p.Exam.Uses, p.Exam.WithoutModel, Object{"baseline": "harness"}
	service, err := identity.Digest(p.Station.Models)
	if err != nil {
		return nil, err
	}
	solver := Object{"product": "hb-file-program", "runtime": binary, "adapter": initial, "model": p.Agent.Model}
	solverName := "hb-file-program"
	settings := Object{}
	var runtime *projection
	if sp := p.SolverProduct(); sp != "" {
		prod := p.Station.Products[sp]
		desc, err := products.Lookup(sp)
		if err != nil {
			return nil, err
		}
		progHash, err := identity.File(filepath.Join(prod.Path, filepath.FromSlash(desc.Program)))
		if err != nil {
			return nil, err
		}
		solver = Object{"product": sp, "runtime": progHash, "adapter": initial, "model": p.Agent.Model}
		solverName = sp
		if len(p.Agent.Settings) > 0 {
			settings = maps.Clone(p.Agent.Settings)
		}
	} else if p.FileProgram() || p.Agent.Runtime != "@portable" {
		runtime, err = projectFiles(p, true)
		if err != nil {
			return nil, err
		}
		solver["runtime"], solver["entry"] = runtime.hash, p.Agent.Runtime
		if p.FileProgram() {
			solver["command"] = p.Agent.Command
		} else {
			py := p.Interpreter
			solver["args"], solver["env"], solver["files"] = p.ProgramArgs(), p.Agent.Env, p.Agent.Files
			solver["python"] = Object{"path": py.Path, "target": py.Target, "sha256": py.SHA256}
		}
	}
	developer := Object{"product": "portable", "runtime": binary, "adapter": binary, "model": p.Developer.Model}
	devName := "portable"
	if p.Developer.Product != "portable" {
		dprod := p.Station.Products[p.Developer.Product]
		ddesc, err := products.Lookup(p.Developer.Product)
		if err != nil {
			return nil, err
		}
		dprogHash, err := identity.File(filepath.Join(dprod.Path, filepath.FromSlash(ddesc.Program)))
		if err != nil {
			return nil, err
		}
		developer = Object{"product": p.Developer.Product, "runtime": dprogHash, "adapter": binary, "model": p.Developer.Model}
		devName = p.Developer.Product
	}
	budget := Object{}
	for key, n := range p.Limits.RunBudget {
		budget[key] = n
	}
	limits := Object{"score_seconds": p.Limits.ScoreSeconds, "enter_seconds": p.Limits.EnterSeconds, "parallel_runs": p.Limits.Parallel, "run_seconds": p.Agent.HoursPerTask * 3600, "dev_seconds": p.Developer.Hours * 3600, "run_budget": budget, "dev_budget": nil}
	if n := p.Developer.Requests; n > 0 {
		limits["dev_budget"] = Object{"requests": n}
	}
	target := "deliver"
	if len(p.ExamTasks()) == 0 {
		target = "try"
	}
	scope := Object{"sandbox": site.Backend, "tasks": nil, "repeats": 1}
	inputs := Object{"evaluation_id": eid, "products": Object{"solver": solver, "developer": developer}, "harness": initial, "method_id": method["method_id"], "materials": hashes, "settings": settings, "developer": p.Station.Raw["developer"], "limits": limits, "exam": exam, "target": target, "checks": layout.Checks, "new_verifier": true, "model_service": service, "scope": scope, "material_files": files, "registered": []any{}}
	var examBackendSummary Object
	if p.RemoteExam() {
		eb, err := verifyRemoteExamDescriptor(p, inputs, evaluation)
		if err != nil {
			return nil, err
		}
		inputs["exam_backend"] = eb
		examBackendSummary = eb
	}
	id, err := identity.Digest(inputs)
	if err != nil {
		return nil, err
	}
	binding := Object{"evaluation": eid, "checks": layout.Checks, "new_verifier": true, "solver": solver, "harness": initial, "run_seconds": limits["run_seconds"]}
	session := qualification.Session{Resume: true, Request: qualification.Request{Root: filepath.Join(root, "task-check"), Binding: binding, Order: order, Tasks: all, Verifiers: verifiers, Sides: sides}}
	scoring := p.Scoring()
	scoring["field"] = "score.json:score"
	summary := Object{"schema_version": 1, "stage": "evaluation", "name": p.Name, "target": target, "method": p.Developer.Method, "site": p.Station.Path, "launch_issues": p.Station.LaunchIssues(), "method_id": method["method_id"], "tasks": Object{"practice": len(p.Tasks.Practice), "exam": len(p.ExamTasks())}, "models": Object{"solver": p.Agent.Model, "developer": p.Developer.Model}, "solver": solverName, "developer": devName, "isolation": false, "warning": site.Warning, "host": host, "budget": p.Budget(), "plan_id": id, "evaluation_id": eid, "scoring": scoring, "initial_harness": initial, "checks": order, "scope": scope, "materials": files, "check_samples": samples, "not_selected": []string{}, "program": p.Program(), "split": split}
	summary["not_selected"] = skipped
	if examBackendSummary != nil {
		summary["exam_backend"] = examBackendSummary
	}
	resolved := &Plan{Project: p, Layout: layout, Session: session, Method: method, Evaluation: evaluation, Inputs: inputs, Summary: summary, ID: id, Executable: exe, editable: editable, runtime: runtime}
	if err = resolved.bindBaseline(); err != nil {
		return nil, err
	}
	return resolved, nil
}

func verifyRemoteExamDescriptor(p *project.Project, inputs, evaluation Object) (Object, error) {
	descPath := filepath.Join(p.Root, p.Exam.Descriptor)
	f, err := os.OpenFile(descPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("PLAN_CHANGED: exam descriptor unreadable")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, errors.New("PLAN_CHANGED: invalid exam descriptor file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return nil, errors.New("PLAN_CHANGED: exam descriptor unreadable")
	}
	desc, err := examproto.VerifyDescriptor(raw, p.Exam.ServerKey)
	if err != nil {
		return nil, fmt.Errorf("PLAN_CHANGED: %w", err)
	}
	tmp := &Plan{Project: p, Evaluation: evaluation, Inputs: inputs}
	localBinding, err := tmp.ExamBinding()
	if err != nil {
		return nil, err
	}
	if desc["binding"] != localBinding["digest"] {
		return nil, errors.New("PLAN_CHANGED: project grading, practice cases or solver conditions differ from the signed exam descriptor")
	}
	packHash, ok1 := desc["pack"].(string)
	sceneHash, ok2 := desc["scenario_hash"].(string)
	if !ok1 || len(packHash) != 64 || !ok2 || len(sceneHash) != 64 {
		return nil, errors.New("PLAN_CHANGED: exam descriptor missing pack or scenario_hash")
	}
	var descTasks []string
	if list, ok := desc["tasks"].([]any); ok {
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, errors.New("PLAN_CHANGED: exam descriptor has invalid tasks")
			}
			descTasks = append(descTasks, s)
		}
	}
	if !slices.Equal(descTasks, p.RemoteTasks) {
		return nil, errors.New("PLAN_CHANGED: exam descriptor tasks mismatch")
	}
	sum := sha256.Sum256(raw)
	return Object{
		"backend":           p.Exam.Backend,
		"server_key":        p.Exam.ServerKey,
		"grant":             p.Exam.Grant,
		"pack":              packHash,
		"scenario_hash":     sceneHash,
		"descriptor_sha256": fmt.Sprintf("%x", sum),
		"tasks":             p.RemoteTasks,
	}, nil
}
