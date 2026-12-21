package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"harness-builder/internal/site"
)

func assessIssue(code, path, message string, user bool) Object {
	return Object{"code": code, "path": path, "message": message, "requires_user": user}
}

func assessIncomplete(issues []Object, cases []string, stage, action string) Object {
	return Object{
		"schema_version": 1, "stage": stage, "ready": false,
		"plan_id": nil, "evaluation_id": nil, "issues": issues,
		"next_action": action, "cases": cases,
	}
}

func assessSection(data Object, key string) (Object, error) {
	value, exists := data[key]
	if !exists {
		return Object{}, nil
	}
	section, ok := value.(Object)
	if !ok {
		return nil, fmt.Errorf("[%s] must be a table", key)
	}
	return section, nil
}

func assessTruthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case []string:
		return len(v) > 0
	case []any:
		return len(v) > 0
	case Object:
		return len(v) > 0
	}
	return true
}

func assessText(value any) bool {
	s, ok := value.(string)
	return ok && strings.TrimSpace(s) != ""
}

func assessNumber(value any) bool {
	switch v := value.(type) {
	case int, int64:
		return true
	case float64:
		return !math.IsNaN(v) && !math.IsInf(v, 0)
	case json.Number:
		if _, err := v.Int64(); err == nil {
			return true
		}
		f, err := v.Float64()
		return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return false
}

func assessInside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// assessResolve only accepts existing paths whose real target stays in root.
func assessResolve(root, name string) (string, bool) {
	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	path = filepath.Clean(path)
	if !assessInside(root, path) {
		return "", false
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil || !assessInside(root, path) {
		return "", false
	}
	return path, true
}

func assessRegular(root, name string) bool {
	path, ok := assessResolve(root, name)
	if !ok {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func assessCases(root, folder string) ([]string, error) {
	cases := []string{}
	if folder == "" {
		return cases, nil
	}
	info, err := os.Stat(folder)
	if err != nil || !info.IsDir() {
		return cases, nil
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !identifier.MatchString(name) {
			continue
		}
		path := filepath.Join(folder, name)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if assessRegular(root, filepath.Join(path, "instruction.md")) {
			cases = append(cases, name)
		}
	}
	slices.Sort(cases)
	return cases, nil
}

func sampleIssues(grading Object) []Object {
	issues := []Object{}
	checks, ok := grading["checks"].(Object)
	if !ok || len(checks) == 0 {
		return append(issues, assessIssue("SAMPLES_REQUIRED", "evaluation.checks",
			"Provide known reference and wrong submissions with expected reference, wrong and empty scores.", true))
	}
	for _, tid := range slices.Sorted(maps.Keys(checks)) {
		check, object := checks[tid].(Object)
		prefix := "evaluation.checks." + tid
		for _, key := range []string{"reference", "wrong", "score", "wrong_score", "empty_score"} {
			text := key == "reference" || key == "wrong"
			valid := false
			if object {
				if text {
					valid = assessText(check[key])
				} else {
					valid = assessNumber(check[key])
				}
			}
			if !valid {
				message := "Confirm the expected numeric score."
				if text {
					message = "Specify a private sample folder."
				}
				issues = append(issues, assessIssue("SAMPLE_FIELD_REQUIRED", prefix+"."+key, message, !text))
			}
		}
	}
	return issues
}

func Assess(root, given string, data Object) (Object, error) {
	sections := make([]Object, 0, 4)
	for _, key := range []string{"agent", "tasks", "developer", "evaluation"} {
		section, err := assessSection(data, key)
		if err != nil {
			return nil, err
		}
		sections = append(sections, section)
	}
	agent, tasks, dev, grading := sections[0], sections[1], sections[2], sections[3]
	path := "tasks"
	if value, exists := tasks["path"]; exists {
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, errors.New("[tasks] path must be a folder name")
		}
		path = text
	}
	base := root
	if abs, err := filepath.Abs(base); err == nil {
		base = abs
	}
	if real, err := filepath.EvalSymlinks(base); err == nil {
		base = real
	}
	folder, _ := assessResolve(base, path)
	cases, err := assessCases(base, folder)
	if err != nil {
		return nil, err
	}
	harbor := len(cases) > 0
	for _, tid := range cases {
		if !assessRegular(base, filepath.Join(folder, tid, "task.toml")) ||
			!assessRegular(base, filepath.Join(folder, tid, "tests", "test.sh")) {
			harbor = false
			break
		}
	}
	issues := []Object{}
	need := func(code, field, message string, user bool) {
		issues = append(issues, assessIssue(code, field, message, user))
	}

	rule, hasRule := grading["rule"]
	if hasRule && rule != nil {
		valid := false
		if text, ok := rule.(string); ok && strings.TrimSpace(text) != "" {
			if rulePath, safe := assessResolve(base, text); safe {
				if info, err := os.Stat(rulePath); err == nil && info.Mode().IsRegular() {
					raw, err := os.ReadFile(rulePath)
					if err != nil {
						return nil, err
					}
					valid = len(bytes.Trim(raw, " \t\n\r\v\f")) > 0
				}
			}
		}
		if !valid {
			need("SCORING_RULE_REQUIRED", "evaluation.rule", "Specify a nonempty scoring rule file.", true)
		}
	} else if !harbor || agentHasRuntime(agent) {
		need("SCORING_RULE_REQUIRED", "evaluation.rule", "Provide the user scoring standard with --rule FILE.", true)
	}
	if len(issues) > 0 {
		return assessIncomplete(issues, cases, "evaluation", "request_scoring_rule"), nil
	}
	if len(cases) == 0 {
		need("TASKS_REQUIRED", "tasks.path", fmt.Sprintf("Add cases with instruction.md under %s.", path), false)
	}
	if !assessTruthy(tasks["practice"]) || !assessTruthy(tasks["exam"]) {
		need("SPLIT_REQUIRED", "tasks", "Confirm separate practice and exam groups before scoring.", true)
	}
	_, fileProgram := agent["runtime"]
	if fileProgram {
		issues = append(issues, sampleIssues(grading)...)
		for _, key := range []string{"agent.command", "agent.editable", "evaluation.command", "evaluation.artifact"} {
			section, name := agent, key[strings.IndexByte(key, '.')+1:]
			if key[:strings.IndexByte(key, '.')] == "evaluation" {
				section = grading
			}
			if !assessTruthy(section[name]) {
				need("PROGRAM_INPUT_REQUIRED", key, fmt.Sprintf("Specify %s for the file program.", key), false)
			}
		}
	} else if !assessTruthy(agent["product"]) {
		need("AGENT_REQUIRED", "agent.product", "Choose a site product or declare an agent.runtime.", false)
	}
	found, exists, err := site.Find(root, given, false)
	if err != nil {
		return nil, err
	}
	if !exists {
		need("SITE_REQUIRED", "site.toml", "Run hb-host prepare to preview machine setup, or specify --site FILE.", false)
	} else {
		machine, err := site.Load(found)
		if err != nil {
			return nil, err
		}
		for _, value := range []any{agent["product"], dev["product"]} {
			if !assessTruthy(value) {
				continue
			}
			name, ok := value.(string)
			product, known := machine.Products[name]
			if !ok || !known {
				need("PRODUCT_REQUIRED", "site.products", fmt.Sprintf("Configure the product runtime in %s.", found), false)
				continue
			}
			if !product.Builtin {
				if info, err := os.Stat(product.Path); err != nil || !info.IsDir() {
					need("PRODUCT_REQUIRED", "site.products."+name+".path",
						fmt.Sprintf("Install %s at %s or update its path in %s.", name, product.Path, found), false)
				}
			}
		}
	}
	for _, setting := range []struct {
		field string
		value any
	}{
		{"agent.model", agent["model"]},
		{"developer.product", dev["product"]},
		{"developer.model", dev["model"]},
	} {
		text, ok := setting.value.(string)
		if !ok || strings.TrimSpace(text) == "" || placeholder.MatchString(text) {
			need("SETTING_REQUIRED", setting.field, fmt.Sprintf("Specify %s in project.toml.", setting.field), false)
		}
	}
	action := "plan"
	if len(issues) > 0 {
		action = "complete_project"
	}
	return assessIncomplete(issues, cases, "intake", action), nil
}

func agentHasRuntime(agent Object) bool {
	_, ok := agent["runtime"]
	return ok
}
