// Package project inspects project inputs without executing project code.
package project

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"harness-builder/internal/site"
)

type Object = map[string]any

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
var splits = [][2]string{{"dev", "holdout"}, {"practice", "exam"}, {"train", "test"}, {"dev", "test"}, {"train", "holdout"}, {"train", "eval"}, {"development", "reserved"}}
var labels = strings.Fields("answers labels expected references gold ground_truth targets")
var excluded = strings.Fields("state output task-check scenario private secrets credentials node_modules venv __pycache__ dist build archive history deprecated legacy backup old vendor runtimes runtime wrong tasks cases reserved holdout exam test eval blind dev train practice")

type tree struct{ path, practice, exam string }
type inventory struct {
	dataRoots             []string
	remaining             int
	truncated             bool
	trees                 []tree
	scripts, docs, tables []string
}

func stem(name string) string {
	ext := filepath.Ext(name)
	if ext == name {
		return name
	}
	return strings.TrimSuffix(name, ext)
}

func caseID(name string) (string, error) {
	if !utf8.ValidString(name) || strings.TrimSpace(name) == "" {
		return "", errors.New("Each case needs a nonempty text or integer identifier.")
	}
	if identifier.MatchString(name) {
		return name, nil
	}
	sum := sha256.Sum256([]byte(name))
	return fmt.Sprintf("case-%x", sum[:8]), nil
}

func unique(values []string) string {
	if len(values) == 1 {
		return values[0]
	}
	return ""
}

func visible(dir string) ([]os.DirEntry, error) {
	items, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(items, func(item os.DirEntry) bool {
		return strings.HasPrefix(item.Name(), ".") || item.Type()&os.ModeSymlink != 0
	}), nil
}

// Only collect names. Split trees and private directories are terminal: no
// label, case file or historical artifact becomes an operator candidate.
func (inv *inventory) visit(root, rel string, depth int) error {
	dir := filepath.Join(root, rel)
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	items, err := f.ReadDir(inv.remaining + 1)
	if err != nil && err != io.EOF {
		return err
	}
	if len(items) > inv.remaining {
		items = items[:inv.remaining]
		inv.truncated = true
	}
	inv.remaining -= len(items)
	items = slices.DeleteFunc(items, func(item os.DirEntry) bool {
		name := item.Name()
		return strings.HasPrefix(name, ".") || item.Type()&os.ModeSymlink != 0 || !utf8.ValidString(name) || strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0
	})
	dirs := map[string]bool{}
	for _, item := range items {
		if item.IsDir() {
			dirs[item.Name()] = true
		}
	}
	if depth > 0 {
		matched := false
		for _, split := range splits {
			if dirs[split[0]] && dirs[split[1]] {
				inv.trees = append(inv.trees, tree{rel, split[0], split[1]})
				matched = true
			}
		}
		if matched || slices.Contains(labels, strings.ToLower(filepath.Base(rel))) {
			return nil
		}
	}
	slices.SortFunc(items, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, item := range items {
		path := filepath.Join(rel, item.Name())
		if item.IsDir() {
			if slices.Contains(inv.dataRoots, path) {
				continue
			}
			if slices.Contains(excluded, strings.ToLower(item.Name())) {
				continue
			}
			if depth >= 4 || inv.remaining == 0 {
				inv.truncated = true
				continue
			}
			if err := inv.visit(root, path, depth+1); err != nil {
				return err
			}
			continue
		}
		info, err := item.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			continue
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".py", ".ts", ".sh", ".js":
			inv.scripts = append(inv.scripts, path)
		case ".txt", ".md", ".rst":
			inv.docs = append(inv.docs, path)
		case ".csv", ".jsonl":
			inv.tables = append(inv.tables, path)
		}
	}
	return nil
}

func names(root, folder, side string) ([]string, error) {
	ids := []string{}
	if side == "" || folder == "" {
		return ids, nil
	}
	files, err := visible(filepath.Join(root, folder, side))
	if err != nil {
		return nil, err
	}
	for _, item := range files {
		if item.Type().IsRegular() {
			id, err := caseID(stem(item.Name()))
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func response() Object {
	return Object{"stage": "connect", "created": false, "ready": false, "plan_id": nil, "evaluation_id": nil, "issues": []Object{}}
}

func DiscoverPortable(root, given string) (Object, error) {
	return Discover(root, given, Discovery{Portable: true})
}

type Discovery struct {
	TablePath                      string
	Table                          *Table
	Portable                       bool
	Inputs, Labels, Practice, Exam string
	Arguments                      []string
}

func (d Discovery) directories(root string) ([]string, error) {
	if d.Inputs == "" && d.Labels == "" {
		return nil, nil
	}
	if d.Inputs == "" || d.Labels == "" {
		return nil, errors.New("Use --inputs and --labels together.")
	}
	var roots []string
	for _, name := range []string{d.Inputs, d.Labels} {
		if !filepath.IsLocal(name) || filepath.Clean(name) == "." || slices.Contains(strings.Split(name, "/"), "..") {
			return nil, errors.New("expected a project-relative data folder")
		}
		name = filepath.Clean(name)
		if err := separate(name, roots); err != nil {
			return nil, err
		}
		for _, side := range []string{d.Practice, d.Exam} {
			if !filepath.IsLocal(side) || filepath.Base(side) != side || side == "." || d.Practice == d.Exam {
				return nil, errors.New("Use distinct, single-directory split names.")
			}
			path := filepath.Join(root, name, side)
			actual, err := filepath.EvalSymlinks(path)
			if err != nil || actual != path {
				return nil, errors.New("missing or linked split folder")
			}
			if info, err := os.Stat(path); err != nil || !info.IsDir() {
				return nil, errors.New("expected a split folder")
			}
		}
		roots = append(roots, name)
	}
	return roots, nil
}

func Discover(root, given string, options Discovery) (Object, error) {
	portable := options.Portable
	result := response()
	prefix := []string{"hb-host"}
	if given != "" {
		prefix = append(prefix, "--site", given)
	}
	if info, err := os.Lstat(filepath.Join(root, "project.toml")); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("PROJECT_EXISTS: connect never overwrites project.toml. Review it with plan.")
		}
		result["next_action"], result["next_command"] = "plan", append(prefix, "plan")
		return result, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	roots, err := options.directories(root)
	if err != nil {
		return nil, err
	}
	var table *projection
	protected := roots
	if options.Table != nil {
		table, err = options.Table.read(root, options.TablePath, false)
		if err != nil {
			return nil, err
		}
		protected = []string{filepath.Clean(options.TablePath)}
		if options.Table.Reserved != "" {
			protected = append(protected, filepath.Clean(options.Table.Reserved))
		}
	}
	if info, err := os.Stat(filepath.Join(root, "runtime")); table == nil && len(roots) == 0 && err == nil && info.IsDir() {
		return nil, nil
	}
	inv := inventory{remaining: 2000, dataRoots: roots}
	if err := inv.visit(root, "", 0); err != nil {
		return nil, err
	}
	files, err := visible(root)
	if err != nil {
		return nil, err
	}
	if len(roots) > 0 {
		inv.trees = []tree{{roots[0], options.Practice, options.Exam}, {roots[1], options.Practice, options.Exam}}
	} else if table == nil && len(inv.trees) == 0 {
		for _, item := range files {
			if item.IsDir() {
				base := filepath.Join(root, item.Name())
				children, err := visible(base)
				if err != nil {
					return nil, err
				}
				if len(children) == 1 && children[0].IsDir() && slices.Contains([]string{"dev", "train", "practice"}, children[0].Name()) {
					side := children[0].Name()
					rows, err := visible(filepath.Join(base, side))
					if err != nil {
						return nil, err
					}
					if len(rows) == 1 {
						inv.trees = append(inv.trees, tree{item.Name(), side, ""})
					}
				}
			}
		}
	}
	if table == nil && len(inv.trees) == 0 {
		return nil, nil
	}
	inputs, answers, graders, programs, editable, notes, wrong := []string{}, []string{}, []string{}, []string{}, []string{}, []string{}, []string{}
	var source tree
	for _, pair := range inv.trees {
		if len(roots) > 0 && pair.path == roots[1] || len(roots) == 0 && slices.Contains(labels, strings.ToLower(filepath.Base(pair.path))) {
			answers = append(answers, pair.path)
		} else {
			inputs = append(inputs, pair.path)
			source = pair
		}
	}
	if len(inputs) != 1 {
		source = tree{}
	}
	for _, path := range inv.scripts {
		if filepath.Ext(path) != ".py" || filepath.Base(path) == "__init__.py" {
			continue
		}
		switch stem(filepath.Base(path)) {
		case "score", "grade", "evaluate", "grader":
			graders = append(graders, path)
		default:
			programs = append(programs, path)
		}
	}
	isEditable := func(path string) bool {
		return slices.Contains([]string{"prompt", "system_prompt", "config"}, stem(filepath.Base(path)))
	}
	for _, item := range files {
		name := item.Name()
		if separate(name, protected) != nil {
			continue
		}
		if item.IsDir() {
			switch name {
			case "materials", "notes":
				notes = append(notes, name)
			case "wrong":
				wrong = append(wrong, "wrong/")
			}
			continue
		}
		if !item.Type().IsRegular() {
			continue
		}
		if isEditable(name) {
			editable = append(editable, name)
		}
		if stem(name) == "wrong" {
			wrong = append(wrong, name)
		}
		if strings.HasSuffix(name, ".score.json") {
			info, err := item.Info()
			if err != nil {
				return nil, err
			}
			if info.Sys().(*syscall.Stat_t).Nlink == 1 {
				graders = append(graders, name)
			}
		}
	}
	rubric := false
	for _, doc := range inv.docs {
		if strings.Contains(doc, "/") && isEditable(doc) {
			editable = append(editable, doc)
		}
		switch stem(filepath.Base(doc)) {
		case "rubric", "rules", "scoring":
			rubric = true
		}
	}
	prompt := unique(editable)
	program, env := unique(programs), Object{}
	if portable {
		program = "@portable"
	} else if program != "" {
		if info, _, e := inspectProgram(root, program); e == nil {
			env = info.aliases()
		}
	}
	if portable && len(editable) == 0 {
		prompt = "@task"
	}
	agentFiles := []string{}
	if prompt != "" {
		agentFiles = append(agentFiles, prompt)
	}
	grader, label := unique(graders), unique(answers)
	machine, exists, err := site.Find(root, given, false)
	if err != nil {
		return nil, err
	}
	model, developer := "", "claude-code"
	available := []string{}
	result["site"] = nil
	if exists {
		s, err := site.Load(machine)
		if err != nil {
			return nil, err
		}
		product := s.Products["portable"]
		if !product.Builtin {
			return nil, nil
		}
		available = append(available, "portable")
		model, developer = s.DefaultModel, "portable"
		result["site"] = machine
	}
	issues := []Object{}
	issue := func(code, path, message string, user bool) {
		issues = append(issues, Object{"code": code, "path": path, "message": message, "requires_user": user})
	}
	missing := false
	if grader == "" && (len(graders)+len(programs) > 0 || rubric) {
		issue("SCORER_UNRESOLVED", "evaluation.rule", "Select the fixed scorer or implement the supplied rule. Ask if the rule is missing.", false)
	} else {
		var raw []byte
		if grader != "" {
			raw, err = os.ReadFile(filepath.Join(root, grader))
			if err != nil {
				return nil, err
			}
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			missing = true
			issue("SCORING_RULE_REQUIRED", "evaluation.rule", "Identify the fixed scorer. Do not invent a scoring rule.", true)
		}
	}
	if program == "" || prompt == "" || table == nil && (label == "" || source.path == "") {
		issue("PROGRAM_INPUT_REQUIRED", "draft", "Confirm program, prompt and input/label trees. Without a program use connect --agent portable.", false)
	}
	if program == "" && len(available) > 0 {
		result["agent_options"] = [][]string{slices.Concat(prefix, []string{"connect"}, options.Arguments, []string{"--agent", "portable"})}
	}
	if !exists && portable {
		issue("PRODUCT_REQUIRED", "agent.runtime", "Register the built-in portable runtime in the site.", false)
	}
	if !exists {
		issue("SITE_REQUIRED", "site.toml", "Run hb-host prepare --local --apply.", false)
	}
	var practice, exam []string
	var tasks Object
	unused := []string{}
	if table != nil {
		practice, exam = table.practice, table.exam
		tasks = Object{"path": options.TablePath, "table": options.Table, "practice": practice, "exam": exam}
	} else {
		practice, err = names(root, source.path, source.practice)
		if err != nil {
			return nil, err
		}
		exam, err = names(root, source.path, source.exam)
		if err != nil {
			return nil, err
		}
		tasks = Object{"path": source.path, "labels": label, "practice_dir": source.practice, "exam_dir": source.exam, "practice": practice, "exam": exam}
		for _, folder := range []string{source.path, label} {
			if folder != "" {
				items, err := visible(filepath.Join(root, folder))
				if err != nil {
					return nil, err
				}
				for _, item := range items {
					if item.IsDir() && item.Name() != source.practice && item.Name() != source.exam {
						unused = append(unused, filepath.Join(folder, item.Name()))
					}
				}
			}
		}
	}
	name := filepath.Base(root)
	if !identifier.MatchString(name) {
		name = "experiment"
	}
	result["draft"] = Object{"format": 2, "name": name, "mode": "paired", "materials": Object{"paths": notes},
		"tasks":      tasks,
		"agent":      Object{"runtime": program, "model": model, "editable": agentFiles, "env": env},
		"evaluation": Object{"rule": grader, "artifact": "result.json", "wrong": unique(wrong), "scores": []int{}},
		"developer":  Object{"product": developer, "model": model, "hours": 0.5, "requests": 40}}
	result["candidates"] = Object{"programs": programs, "graders": graders, "editable": editable, "labels": answers, "inputs": inputs, "materials": notes}
	result["available_agents"], result["discovery_truncated"], result["cases"], result["unselected"] = available, inv.truncated, slices.Concat(practice, exam), unused
	if len(practice)+len(exam) == 0 {
		result["cases"] = []string{}
	}
	contract := Object{"program": "portable", "grader": `python3 SCORER LABEL OUTPUT -> {"score": number}`, "reference": "label file itself", "wrong": "required: valid format but incorrect content", "agent_args": []string{}, "grader_args": []string{"{label}", "{submission}"}, "scores": []string{"reference", "wrong", "empty"}, "model_env": "url, key, model: names only"}
	if !portable {
		contract["program"], contract["agent_args"] = "python3 PROGRAM PROMPT INPUT OUTPUT", defaultArgs
	}
	if strings.HasSuffix(grader, ".score.json") {
		contract["grader"], contract["grader_args"] = "weighted-strings-v1", []string{}
	}
	result["contract"], result["issues"] = contract, issues
	switch {
	case missing:
		result["next_action"] = "request_scoring_rule"
	case len(issues) > 0:
		result["next_action"] = "complete_inputs"
	default:
		result["next_action"] = "confirm_inputs"
		result["next_command"] = append(prefix, "connect", "--apply")
	}
	return result, nil
}
