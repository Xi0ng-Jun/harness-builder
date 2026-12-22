// Package taskcheck restores the original `hb-host setup` and
// `hb-host tasks check --run` options for native projects, without containers.
//
// setup builds <project>/scenario as the same native scenario an approved
// optimization freezes and marks it with "hb-host setup" in site.json;
// RequireCurrent refuses a scenario that no longer matches the configuration
// or the task folders. Check runs the native qualification worker per task
// with an explicit results folder, a known product and score, or a wrong sample.
package taskcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

// Mark is the site.json value that identifies a scenario built by setup.
const Mark = "hb-host setup"

// ScenarioName is the folder setup builds next to project.toml.
const ScenarioName = "scenario"

type Object = map[string]any

// ConfigError is a refusal the CLI reports as a configuration problem (exit 1).
type ConfigError struct{ msg string }

func (e *ConfigError) Error() string { return e.msg }

func refuse(format string, args ...any) error { return &ConfigError{fmt.Sprintf(format, args...)} }

func siteData(scene string) Object {
	raw, err := os.ReadFile(filepath.Join(scene, "site.json"))
	if err != nil {
		return nil
	}
	var data Object
	if json.Unmarshal(raw, &data) != nil {
		return nil
	}
	return data
}

// IsGenerated reports whether scene was built by hb-host setup.
func IsGenerated(scene string) bool {
	return siteData(scene)["generated_by"] == Mark
}

// Scenario is the folder setup builds for the project.
func Scenario(p *plan.Plan) string { return filepath.Join(p.Project.Root, ScenarioName) }

// replaceable mirrors the original: only an earlier generated scenario may be
// replaced; a file, a link or a foreign folder is refused.
func replaceable(dest string) (bool, error) {
	info, err := os.Lstat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var what string
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, _ := os.Readlink(dest)
		what = "a symbolic link to " + target
	case !info.IsDir():
		what = "a file"
	case !IsGenerated(dest):
		what = "a folder that hb-host setup did not make (no setup mark in its site.json)"
	default:
		return true, nil
	}
	return false, refuse("%s exists and is %s; setup replaces only a scenario it made itself, so move it away first", dest, what)
}

func overlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator))
}

// CheckMaterials keeps the developer's materials apart from the named
// folders, with the original wording.
func CheckMaterials(p *project.Project, apart [][2]string) error {
	where := filepath.Join(p.Root, "project.toml") + " [materials] paths"
	for _, raw := range p.Materials.Paths {
		path, err := filepath.Abs(p.MaterialPath(raw))
		if err != nil {
			return err
		}
		for _, pair := range apart {
			other, err := filepath.Abs(pair[1])
			if err != nil {
				return err
			}
			if !overlap(path, other) {
				continue
			}
			how := "contains"
			if path == other {
				how = "is"
			} else if strings.HasPrefix(path, other+string(filepath.Separator)) {
				how = "lies inside"
			}
			return refuse("%s: %s %s %s %s; materials are given to the developer agent, so keep them apart from the tasks, the scenario and the state", where, path, how, pair[0], other)
		}
	}
	return nil
}

// fingerprint records what a scenario was built from.
func fingerprint(p *plan.Plan) (Object, error) {
	tasks := Object{}
	for id, raw := range p.Layout.Tasks {
		tasks[id] = raw.(Object)["tree"]
	}
	checks, err := identity.Digest(p.Layout.Checks)
	if err != nil {
		return nil, err
	}
	return Object{"generated_by": Mark, "project_sha256": p.Project.SourceDigest, "site_sha256": p.Project.Station.Digest,
		"plan_id": p.ID, "task_trees": tasks, "checks_sha256": checks}, nil
}

// Result describes a setup run.
type Result struct {
	Scenario string
	Replaced bool
	Practice []string
	Exam     []string
}

// Setup builds the scenario next to its destination, then puts it in place.
// busy reports whether an experiment of the project is running.
func Setup(ctx context.Context, p *plan.Plan, busy func() (string, error)) (*Result, error) {
	if err := ContainerOnly(p.Project.Root, p.Project.Tasks.Path); err != nil {
		return nil, err
	}
	dest := Scenario(p)
	if err := CheckMaterials(p.Project, [][2]string{{"the scenario", dest}, {"the state", filepath.Join(p.Project.Root, ".hb")}}); err != nil {
		return nil, err
	}
	replacing, err := replaceable(dest)
	if err != nil {
		return nil, err
	}
	if busy != nil {
		if held, err := busy(); err != nil {
			return nil, err
		} else if held != "" {
			return nil, refuse("%s is in use by a running %s; stop it or wait for it, then run setup again", filepath.Join(p.Project.Root, ".hb"), held)
		}
	}
	scratch, err := os.MkdirTemp(p.Project.Root, ".hb-setup-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	scene, err := p.StageScenario(ctx, scratch)
	if err != nil {
		return nil, err
	}
	if err = normalizeScenario(scene, p); err != nil {
		return nil, err
	}
	start := filepath.Join(scene, "harness", "start")
	if _, err := os.Lstat(start); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(start), 0700); err != nil {
			return nil, err
		}
		wrapper := "#!/bin/sh\nexec \"" + p.Executable + "\" _worker run \"$@\"\n"
		if err := os.WriteFile(start, []byte(wrapper), 0700); err != nil {
			return nil, err
		}
	}
	mark, err := fingerprint(p)
	if err != nil {
		return nil, err
	}
	data := siteData(scene)
	if data == nil {
		return nil, errors.New("staged scenario has no site.json")
	}
	for k, v := range mark {
		data[k] = v
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(scene, "site.json"), append(raw, '\n'), 0600); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if replacing {
		if err = os.Rename(dest, filepath.Join(scratch, "old")); err != nil {
			return nil, err
		}
	}
	if err = os.Rename(scene, dest); err != nil {
		return nil, err
	}
	r := &Result{Scenario: dest, Replaced: replacing}
	for _, c := range p.Project.Cases {
		if c.Side == "practice" {
			r.Practice = append(r.Practice, c.ID)
		} else {
			r.Exam = append(r.Exam, c.ID)
		}
	}
	return r, nil
}

// normalizeScenario fills the models and developer keys required by
// scenario.Load on a setup-built scenario without modifying the frozen snapshot
// schema used by optimize.
func normalizeScenario(scene string, p *plan.Plan) error {
	path := filepath.Join(scene, "scenario.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfg Object
	if err = json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	models, _ := cfg["models"].(Object)
	if models == nil {
		models = Object{}
	}
	for _, k := range []string{
		"upstream_url", "upstream_key_env", "upstream_auth_header", "upstream_auth_prefix",
		"developer_upstream_url", "developer_upstream_key_env",
		"developer_upstream_auth_header", "developer_upstream_auth_prefix",
		"listen_host", "listen_port", "url_host",
	} {
		if v, ok := p.Project.Station.Models[k]; ok && v != nil {
			if s, isStr := v.(string); isStr && s == "" && k != "upstream_auth_prefix" && k != "developer_upstream_auth_prefix" {
				continue
			}
			models[k] = v
		}
	}
	cfg["models"] = models
	if dev, ok := cfg["developer"].(Object); ok {
		delete(dev, "backend")
		cfg["developer"] = dev
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0600)
}

// RequireCurrent refuses a scenario that no longer matches the configuration
// or the task folders. ids names the tasks to compare; nil means all tasks.
func RequireCurrent(p *plan.Plan, scene string, ids []string) error {
	data := siteData(scene)
	if data["generated_by"] != Mark {
		return refuse("no scenario built by setup at %s; run hb-host setup first", scene)
	}
	mark, err := fingerprint(p)
	if err != nil {
		return err
	}
	config := filepath.Join(p.Project.Root, "project.toml")
	if data["project_sha256"] != mark["project_sha256"] || data["site_sha256"] != mark["site_sha256"] {
		return refuse("%s or %s changed since the last setup; run hb-host setup again", config, p.Project.Station.Path)
	}
	saved, _ := data["task_trees"].(Object)
	current := mark["task_trees"].(Object)
	if ids == nil {
		for id := range current {
			ids = append(ids, id)
		}
		for id := range saved {
			if current[id] == nil {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
	}
	sources := map[string]string{}
	for _, c := range p.Project.Cases {
		sources[c.ID] = filepath.Join(p.Project.Root, c.Source)
	}
	for _, id := range ids {
		if saved[id] == nil || saved[id] != current[id] {
			return refuse("task %s: %s changed since the last setup; run hb-host setup again", id, sources[id])
		}
		if tree, err := identity.Tree(filepath.Join(scene, "tasks", id)); err != nil || tree != current[id] {
			return refuse("task %s: %s was modified after setup; run hb-host setup again", id, filepath.Join(scene, "tasks", id))
		}
	}
	if data["checks_sha256"] != mark["checks_sha256"] || data["plan_id"] != mark["plan_id"] {
		return refuse("%s or %s changed since the last setup; run hb-host setup again", config, p.Project.Station.Path)
	}
	return nil
}

// ContainerOnly refuses Harbor task folders that need a container image:
// this build runs tasks natively and never starts Docker.
func ContainerOnly(root, tasks string) error {
	if tasks == "" {
		return nil
	}
	folder := tasks
	if !filepath.IsAbs(folder) {
		folder = filepath.Join(root, folder)
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil
	}
	var images []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		for _, name := range []string{"environment/Dockerfile", "environment/docker-compose.yaml", "tests/Dockerfile", "tests/docker-compose.yaml"} {
			if _, err := os.Lstat(filepath.Join(folder, e.Name(), name)); err == nil {
				images = append(images, e.Name())
				break
			}
		}
	}
	if len(images) > 0 {
		return refuse("task %s needs a container image (environment/Dockerfile or docker-compose.yaml); this build runs tasks natively without Docker, so container tasks cannot be set up or run", strings.Join(images, ", "))
	}
	return nil
}
