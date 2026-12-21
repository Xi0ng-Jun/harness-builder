package experiment

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"harness-builder/internal/identity"
)

func brief(result Object) Object {
	return Object{"exit_code": result["exit_code"], "timed_out": result["timed_out"], "seconds": result["seconds"]}
}

func (r *Runtime) enterProbe(area, task string) (bool, Object, error) {
	dir, err := allocate(r.State, area+"/enters", "e")
	if err != nil {
		return false, nil, err
	}
	work, err := ensure(r.State, area+"/work")
	if err != nil {
		return false, nil, err
	}
	// A built-in no-op replaces the external `true` command on a bare host.
	command := []string{r.Plan.Executable, "--version"}
	data := Object{"area": area, "enter": filepath.Base(dir), "task": task, "command": command, "work": work}
	if err = r.append(event{"enter_started", data}); err != nil {
		return false, nil, err
	}
	result, err := r.worker(r.ctx, dir, "enter", task, r.Plan.Project.Limits.EnterSeconds, []string{"HB_WORK=" + work}, command...)
	if err != nil {
		data["error"] = err.Error()
		return false, nil, errors.Join(err, seal(dir), r.append(event{"enter_aborted", data}))
	}
	data["enter_result"] = result
	if err = store(filepath.Join(dir, "record.json"), data); err != nil {
		return false, nil, err
	}
	if err = seal(dir); err != nil {
		return false, nil, err
	}
	facts := brief(result)
	facts["enter"], facts["command"] = data["enter"], command
	return succeeded(result), facts, r.append(event{"enter_finished", data})
}

func (r *Runtime) rescore(area, task, source string) (bool, Object, error) {
	dir, err := allocate(r.State, area+"/scores", "s")
	if err != nil {
		return false, nil, err
	}
	product := filepath.Join(dir, "product")
	if err = os.Mkdir(product, 0700); err != nil {
		return false, nil, err
	}
	if err = os.CopyFS(product, os.DirFS(source)); err != nil {
		return false, nil, err
	}
	hash, err := identity.Tree(product)
	if err != nil {
		return false, nil, err
	}
	data := Object{"area": area, "score": filepath.Base(dir), "task": task, "source": source, "product_hash": hash}
	if err = r.append(event{"score_started", data}); err != nil {
		return false, nil, err
	}
	result, err := r.score(r.ctx, dir, task, product)
	if err != nil {
		data["error"] = err.Error()
		return false, nil, errors.Join(err, seal(dir), r.append(event{"score_aborted", data}))
	}
	data["score_result"] = result
	if err = store(filepath.Join(dir, "record.json"), data); err != nil {
		return false, nil, err
	}
	if err = seal(dir); err != nil {
		return false, nil, err
	}
	facts := brief(result)
	facts["score_id"], facts["score"] = data["score"], scoreValue(dir)
	return succeeded(result), facts, r.append(event{"score_finished", data})
}

func (r *Runtime) workspaceProbe(area string) (bool, Object, error) {
	start := time.Now()
	entries, err := os.ReadDir(filepath.Join(r.scene, "practice"))
	if err != nil {
		return false, nil, err
	}
	tasks := []string{}
	for _, e := range entries {
		if e.IsDir() {
			tasks = append(tasks, e.Name())
		}
	}
	expected := slices.Clone(r.Plan.Project.Tasks.Practice)
	slices.Sort(expected)
	model := r.Plan.Project.Developer.Model
	key, err := r.proxy.Issue(area+"/sandbox", "check", model, nil, "developer")
	if err != nil {
		return false, nil, err
	}
	body, _ := json.Marshal(Object{"model": model + "-other"})
	req, err := http.NewRequestWithContext(r.ctx, "POST", r.url+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return false, nil, err
	}
	req.Header.Set("X-Api-Key", key)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	usage, closeErr := r.proxy.CloseKey(key, time.Second)
	if resp != nil {
		resp.Body.Close()
	}
	if err != nil || closeErr != nil {
		return false, nil, errors.Join(err, closeErr)
	}
	facts := Object{"tasks": tasks, "other_model": Object{"status": resp.StatusCode}, "backend": "trusted-native", "isolation": false, "network": "host",
		"model_requests_forwarded": usage["requests"], "exit_code": 0, "timed_out": false, "seconds": time.Since(start).Seconds()}
	return resp.StatusCode == 403 && usage["requests"] == int64(0) && slices.Equal(tasks, expected), facts, nil
}

func (r *Runtime) Check() (string, bool, error) {
	if err := r.recheck(); err != nil {
		return "", false, err
	}
	dir, err := allocate(r.State, "check", "c")
	if err != nil {
		return "", false, err
	}
	id := filepath.Base(dir)
	area := "check/" + id
	task := r.Plan.Project.Tasks.Practice[0]
	if err = r.begin(event{"check_started", Object{"check": id, "task": task, "seconds": nil, "enter_command": []string{r.Plan.Executable, "--version"}, "sandbox": "trusted-native"}}); err != nil {
		return id, false, err
	}
	ok := true
	step := func(name string, passed bool, facts Object) error {
		ok = ok && passed
		return r.append(event{"check_step", Object{"check": id, "step": name, "ok": passed, "facts": facts}})
	}
	passed, facts, err := r.enterProbe(area, task)
	if err != nil {
		return id, false, err
	}
	if err = step("enter", passed, facts); err != nil {
		return id, false, err
	}
	empty, err := ensure(r.State, area+"/empty")
	if err != nil {
		return id, false, err
	}
	passed, facts, err = r.rescore(area, task, empty)
	if err != nil {
		return id, false, err
	}
	if err = step("score_empty", passed, facts); err != nil {
		return id, false, err
	}
	record, err := r.run(r.ctx, r.initial(area, "check", task))
	if err != nil {
		return id, false, err
	}
	run, score := record["run_result"].(Object), record["score_result"].(Object)
	invalid, usage := record["invalid"].(Object), record["usage"].(Object)
	runDir := filepath.Join(dir, "runs", record["run"].(string))
	first := scoreValue(runDir)
	passed = succeeded(run) && succeeded(score) && invalid["verdict"] == "valid" && usage["requests"] != json.Number("0")
	facts = Object{"run": record["run"], "run_seconds": record["run_seconds"], "run_command": brief(run), "score_command": brief(score),
		"invalid": invalid, "score": first, "solver_settings": record["solver_settings"], "model": usage}
	if imported, ok := r.Plan.Inputs["baseline_import"].(Object); ok && !sameStudy(usage["response_models"], imported["response_models"]) {
		passed, facts["error"] = false, "Solver response model differs from imported baseline"
	}
	if err = step("run_initial", passed, facts); err != nil {
		return id, false, err
	}
	passed, facts, err = r.rescore(area, task, filepath.Join(runDir, "out"))
	if err != nil {
		return id, false, err
	}
	facts["first_score"], facts["same_score"] = first, first == facts["score"]
	if err = step("score_again", passed, facts); err != nil {
		return id, false, err
	}
	passed, facts, err = r.workspaceProbe(area)
	if err != nil {
		return id, false, err
	}
	if err = step("workspace", passed, facts); err != nil {
		return id, false, err
	}
	return id, ok, r.append(event{"check_finished", Object{"check": id, "ok": ok}})
}
