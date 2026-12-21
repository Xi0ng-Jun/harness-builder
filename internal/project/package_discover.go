package project

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"harness-builder/internal/site"
)

// packageChildren lists only ordinary, non-hidden entries in an unlinked
// directory, matching read-only discovery.
func packageChildren(folder string) ([]os.DirEntry, error) {
	info, err := os.Lstat(folder)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return []os.DirEntry{}, nil
	}
	return visible(folder)
}

func packageLinked(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

func packageRegular(entry os.DirEntry) bool {
	info, err := entry.Info()
	return err == nil && info.Mode().IsRegular()
}

func packageDir(entry os.DirEntry) bool {
	info, err := entry.Info()
	return err == nil && info.IsDir()
}

func packageRuleText(raw []byte) bool {
	return len(bytes.Trim(raw, " \t\n\r\v\f")) > 0
}

// DiscoverPackage reports read-only candidates for an ordinary file program
// project. It never creates or changes project files.
func DiscoverPackage(root, given string) (Object, error) {
	result := response()
	issues := []Object{}
	issue := func(code, path, message string, user bool) {
		issues = append(issues, Object{"code": code, "path": path, "message": message, "requires_user": user})
	}

	programs := []string{}
	source := filepath.Join(root, "runtime")
	addPrograms := func(folder, prefix string) error {
		entries, err := packageChildren(folder)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(folder, entry.Name())
			if packageRegular(entry) && syscall.Access(path, 1) == nil {
				programs = append(programs, filepath.Join(prefix, entry.Name()))
			}
		}
		return nil
	}
	if err := addPrograms(source, ""); err != nil {
		return nil, err
	}
	if !packageLinked(source) {
		if err := addPrograms(filepath.Join(source, "bin"), "bin"); err != nil {
			return nil, err
		}
	}

	rules, graders := []string{}, []string{}
	grading, err := packageChildren(filepath.Join(root, "grading"))
	if err != nil {
		return nil, err
	}
	for _, entry := range grading {
		if !packageRegular(entry) {
			continue
		}
		name := entry.Name()
		path := filepath.Join(root, "grading", name)
		ext := filepath.Ext(name)
		switch strings.ToLower(ext) {
		case ".md", ".txt", ".rst", ".json", ".toml", ".yaml", ".yml":
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			if packageRuleText(raw) {
				rules = append(rules, filepath.Join("grading", name))
			}
		}
		if ext == ".py" || syscall.Access(path, 1) == nil {
			graders = append(graders, name)
		}
	}

	samples := []string{}
	nameCounts := map[string]int{}
	private, err := packageChildren(filepath.Join(root, "private"))
	if err != nil {
		return nil, err
	}
	for _, folder := range private {
		children, err := packageChildren(filepath.Join(root, "private", folder.Name()))
		if err != nil {
			return nil, err
		}
		for _, entry := range children {
			if !packageRegular(entry) {
				continue
			}
			name := entry.Name()
			samples = append(samples, filepath.Join("private", folder.Name(), name))
			if artifactName.MatchString(name) {
				nameCounts[name]++
			}
		}
	}
	artifacts := []string{}
	for name, count := range nameCounts {
		if count >= 2 {
			artifacts = append(artifacts, name)
		}
	}
	slices.Sort(artifacts)

	cases := []string{}
	caseEntries, err := packageChildren(filepath.Join(root, "cases"))
	if err != nil {
		return nil, err
	}
	for _, entry := range caseEntries {
		name := entry.Name()
		if !identifier.MatchString(name) {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, "cases", name, "instruction.md"))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		cases = append(cases, name)
	}

	rootEntries, err := packageChildren(root)
	if err != nil {
		return nil, err
	}
	editable := []string{}
	adapterRequired := false
	for _, entry := range rootEntries {
		name := entry.Name()
		if packageDir(entry) && slices.Contains([]string{"plugins", "prompts", "config"}, name) {
			editable = append(editable, name+"/")
		} else if packageRegular(entry) && slices.Contains([]string{"config", "prompt", "settings"}, stem(name)) {
			editable = append(editable, name)
		}
		switch filepath.Ext(name) {
		case ".py", ".csv", ".jsonl":
			adapterRequired = true
		}
		if name == "rules.md" {
			adapterRequired = true
		}
	}

	if len(rules) == 0 && adapterRequired {
		issue("ADAPTER_REQUIRED", "evaluation.rule",
			"No matching adapter. Identify the existing scorer; for row-wise CSV/JSONL use connect --table. Use hb-host start or guide to adapt the original commands.", false)
	} else if len(rules) == 0 {
		issue("SCORING_RULE_REQUIRED", "evaluation.rule",
			"Provide the fixed user scoring standard in grading/ (e.g. rules.md).", true)
	}
	for _, item := range []struct {
		values         []string
		field, message string
	}{
		{programs, "agent.command", "Add an executable in runtime/ or runtime/bin/."},
		{graders, "evaluation.command", "Add a Python script or executable grader in grading/."},
		{artifacts, "evaluation.checks", "Use the same output filename in two private/<name>/ sample folders."},
	} {
		if len(item.values) == 0 {
			issue("PROGRAM_INPUT_REQUIRED", item.field, item.message, false)
		}
	}
	if len(cases) == 0 {
		issue("TASKS_REQUIRED", "tasks.path", "Add cases/<id>/instruction.md and input/.", false)
	}
	for _, tid := range cases {
		info, err := os.Lstat(filepath.Join(root, "cases", tid, "input"))
		if err != nil || !info.IsDir() {
			issue("INPUT_REQUIRED", "cases/"+tid+"/input", "Add a public input directory.", false)
		}
	}

	machine, found, err := site.Find(root, given, false)
	if err != nil {
		return nil, err
	}
	if !found {
		issue("SITE_REQUIRED", "site.toml", "Preview the developer runtime with hb-host prepare.", false)
	}
	product := "claude-code"
	result["site"] = nil
	if found {
		station, err := site.Load(machine)
		if err != nil {
			return nil, err
		}
		if station.Raw["backend"] == site.Backend {
			product = "portable"
		}
		result["site"] = machine
	}

	name := filepath.Base(root)
	if !identifier.MatchString(name) {
		name = "experiment"
	}
	draft := Object{
		"format": 2,
		"name":   name,
		"agent": Object{
			"runtime": "runtime", "command": []string{}, "editable": []string{}, "model": "",
		},
		"tasks": Object{
			"path": "cases", "practice": []string{}, "exam": []string{},
		},
		"evaluation": Object{
			"rule": "", "command": []string{}, "artifact": "", "checks": Object{},
		},
		"developer": Object{
			"method": "default", "hours": 0.75, "requests": 200, "product": product, "model": "",
		},
	}

	action := "confirm_inputs"
	if len(issues) > 0 {
		if issues[0]["code"] == "SCORING_RULE_REQUIRED" {
			action = "request_scoring_rule"
		} else {
			action = "complete_inputs"
		}
	}
	result["cases"] = cases
	result["candidates"] = Object{
		"programs": programs, "rules": rules, "graders": graders,
		"samples": samples, "artifacts": artifacts, "editable": editable,
	}
	result["draft"] = draft
	result["next_action"] = action
	result["issues"] = issues
	result["sample_fields"] = Object{
		"reference": "", "wrong": "", "score": nil, "wrong_score": nil, "empty_score": nil,
	}
	result["requires_confirmation"] = []string{
		"evaluation", "agent.command", "agent.editable", "tasks", "agent.model", "developer",
	}
	return result, nil
}
