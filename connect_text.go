package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/plan"
	"harness-builder/internal/products"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
	"harness-builder/internal/window"
)

type connectExtOptions struct {
	handoff   string
	includes  []string
	agent     string
	apply     bool
	check     bool
	timeLimit string
	discArgs  []string
}

var (
	handoffProtectedDirs = []string{
		"private", "state", "output", "task-check", "scenario", "secrets", "credentials",
		"answers", "labels", "expected", "references", "gold", "ground_truth", "targets",
		"reserved", "holdout", "exam", "test", "eval", "blind",
	}
	handoffCredentialFiles = []string{".env", "site.toml", "credentials.json", "id_rsa", "id_ed25519"}
	issueTagRe             = regexp.MustCompile(`^[A-Z][A-Z_0-9]+$`)
)

func parseConnectExtended(args []string) (connectExtOptions, error) {
	var o connectExtOptions
	takeVal := func(i *int, flag, val string, inline bool) (string, error) {
		if !inline {
			*i++
			if *i >= len(args) || strings.HasPrefix(args[*i], "--") {
				return "", fmt.Errorf("missing value for %s", flag)
			}
			val = args[*i]
		}
		if strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("invalid value for %s", flag)
		}
		return val, nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		key, val, inline := strings.Cut(arg, "=")
		switch key {
		case "--handoff":
			if o.handoff != "" {
				return o, errors.New("duplicate --handoff option")
			}
			v, err := takeVal(&i, key, val, inline)
			if err != nil {
				return o, err
			}
			o.handoff = v
		case "--include":
			v, err := takeVal(&i, key, val, inline)
			if err != nil {
				return o, err
			}
			o.includes = append(o.includes, v)
		case "--agent":
			if o.agent != "" {
				return o, errors.New("duplicate --agent option")
			}
			v, err := takeVal(&i, key, val, inline)
			if err != nil {
				return o, err
			}
			o.agent = v
		case "--apply":
			if inline || o.apply {
				return o, errors.New("invalid --apply option")
			}
			o.apply = true
		case "--check":
			if inline || o.check {
				return o, errors.New("invalid --check option")
			}
			o.check = true
		case "--time-limit":
			if o.timeLimit != "" {
				return o, errors.New("duplicate --time-limit option")
			}
			v, err := takeVal(&i, key, val, inline)
			if err != nil {
				return o, err
			}
			o.timeLimit = v
		default:
			o.discArgs = append(o.discArgs, arg)
			if !inline && (key == "--inputs" || key == "--labels" || key == "--practice-value" || key == "--exam-value" ||
				key == "--table" || key == "--reserved-table" || key == "--input-field" || key == "--label-field" ||
				key == "--id-field" || key == "--split-field") && i+1 < len(args) {
				i++
				o.discArgs = append(o.discArgs, args[i])
			}
		}
	}
	return o, nil
}

func emitConnectErr(jsonMode bool, err error) int {
	code, action := "REQUEST_REFUSED", "resolve_issues"
	if tag, _, ok := strings.Cut(err.Error(), ":"); ok && issueTagRe.MatchString(tag) {
		code = tag
	}
	if code == "PROJECT_EXISTS" {
		action = "plan"
	}
	if jsonMode {
		issue := project.Object{"code": code, "path": "connect", "message": err.Error(), "requires_user": action == "plan"}
		_ = json.NewEncoder(os.Stdout).Encode(project.Object{
			"schema_version": 1, "stage": "connect", "ready": false, "next_action": action, "issues": []project.Object{issue},
		})
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", err)
	}
	if code == "TIME_LIMIT" {
		return 124
	}
	return 1
}

func emitConnectResult(jsonMode bool, row project.Object) int {
	if row == nil {
		return 0
	}
	issues := rowIssues(row)
	if jsonMode {
		row["schema_version"] = 1
		if err := json.NewEncoder(os.Stdout).Encode(row); err != nil {
			return 1
		}
	} else {
		fmt.Println(describeConnect(row))
	}
	if len(issues) > 0 {
		return 1
	}
	return 0
}

func rowIssues(row project.Object) []project.Object {
	if list, ok := row["issues"].([]project.Object); ok {
		return list
	}
	if raw, ok := row["issues"].([]any); ok {
		out := make([]project.Object, 0, len(raw))
		for _, item := range raw {
			if m, ok := item.(project.Object); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// connectExtendedCLI handles connect --handoff, connect --agent <non-portable>,
// and text-mode connect / connect --apply without falling back to Python.
// Returns (0, false) for --json connect --agent portable or paths handled by connectCLI.
func connectExtendedCLI(args []string, given string, jsonMode bool) (int, bool) {
	if len(args) == 0 || args[0] != "connect" {
		return 0, false
	}
	opts, err := parseConnectExtended(args[1:])
	if err != nil {
		if jsonMode {
			return 0, false
		}
		return emitConnectErr(false, err), true
	}
	hasHandoff := opts.handoff != "" || len(opts.includes) > 0
	nonPortable := opts.agent != "" && opts.agent != "portable"
	if jsonMode && !hasHandoff && !nonPortable {
		return 0, false
	}
	if len(opts.includes) > 0 && opts.handoff == "" {
		return emitConnectErr(jsonMode, errors.New("Use --include only for an explicit --handoff.")), true
	}
	if opts.check && !jsonMode {
		return emitConnectErr(false, errors.New("Use hb-host --json connect --check with a draft on stdin.")), true
	}
	if opts.timeLimit != "" && !opts.apply {
		return emitConnectErr(jsonMode, errors.New("Use --time-limit when creating a project with connect --apply.")), true
	}
	if opts.apply && opts.check {
		return emitConnectErr(jsonMode, errors.New("Choose either --apply or --check.")), true
	}
	if opts.handoff != "" && opts.apply {
		return emitConnectErr(jsonMode, errors.New("Cannot combine --handoff with --apply.")), true
	}
	root, err := os.Getwd()
	if err != nil {
		return emitConnectErr(jsonMode, err), true
	}
	intakeEnd, err := window.Intake()
	if err != nil {
		return emitConnectErr(jsonMode, err), true
	}
	if opts.handoff != "" && intakeEnd != 0 {
		return emitConnectErr(jsonMode, errors.New("Only the original operator may export a handoff.")), true
	}
	deadline := intakeEnd
	if opts.timeLimit != "" {
		secs, err := plan.Duration(opts.timeLimit)
		if err != nil {
			return emitConnectErr(jsonMode, err), true
		}
		deadline = window.Earlier(deadline, time.Now().Unix()+int64(secs))
	}
	if window.Expired(deadline) {
		return deadlineFailure(jsonMode, "connect"), true
	}
	row, err := discoverExtended(root, given, opts)
	if err != nil {
		return emitConnectErr(jsonMode, err), true
	}
	if opts.handoff != "" {
		out, err := exportHandoff(root, row, opts.handoff, opts.includes)
		if err != nil {
			return emitConnectErr(jsonMode, err), true
		}
		return emitConnectResult(jsonMode, out), true
	}
	if opts.apply && !jsonMode {
		return runConnectApplyText(root, given, row, deadline), true
	}
	return emitConnectResult(jsonMode, row), true
}

func discoverExtended(root, given string, opts connectExtOptions) (project.Object, error) {
	if opts.agent != "" && opts.agent != "portable" && !products.Builtin(opts.agent) {
		return nil, fmt.Errorf("Unknown agent %q. Expected portable, claude-code, codex, or dsh.", opts.agent)
	}
	discOpts, err := discoveryOptions(opts.discArgs)
	if err != nil {
		return nil, err
	}
	if opts.agent == "portable" {
		discOpts.Portable = true
	}
	row, err := project.Discover(root, given, discOpts)
	if err != nil {
		return nil, err
	}
	if row == nil && opts.agent != "" && opts.agent != "portable" {
		row = fallbackProductRow(root, given, discOpts, opts.agent)
	}
	if row == nil {
		row, err = project.DiscoverPackage(root, given)
		if err != nil {
			return nil, err
		}
	}
	if row["next_action"] == "plan" {
		if opts.apply || opts.handoff != "" {
			return nil, errors.New("PROJECT_EXISTS: connect never overwrites project.toml. Review it with plan.")
		}
		return row, nil
	}
	if opts.agent != "" && opts.agent != "portable" {
		if err := applyAgentProduct(row, root, given, opts.agent); err != nil {
			return nil, err
		}
	}
	return row, nil
}

func availableProducts(station *site.Site) ([]string, map[string]string) {
	available := []string{}
	problems := map[string]string{}
	if station == nil {
		return available, problems
	}
	if p, ok := station.Products["portable"]; ok && p.Builtin {
		available = append(available, "portable")
	}
	for _, name := range products.Names() {
		prod, ok := station.Products[name]
		if !ok {
			problems[name] = fmt.Sprintf("%s is not registered in site.toml", name)
			continue
		}
		desc, err := products.Lookup(name)
		if err != nil {
			problems[name] = err.Error()
			continue
		}
		if prob := products.RuntimeProblem(prod.Path, desc); prob != "" {
			problems[name] = prob
			continue
		}
		available = append(available, name)
	}
	return available, problems
}

func fallbackProductRow(root, given string, discOpts project.Discovery, agent string) project.Object {
	sitePath, found, err := site.Find(root, given, false)
	var siteVal any
	var model string
	issues := []project.Object{}
	if err == nil && found {
		siteVal = sitePath
		if st, lerr := site.Load(sitePath); lerr == nil {
			model = st.DefaultModel
		}
	} else {
		issues = append(issues, project.Object{
			"code": "SITE_REQUIRED", "path": "site.toml", "message": "Run hb-host prepare --local --apply.", "requires_user": false,
		})
	}
	name := filepath.Base(root)
	tasks := project.Object{"path": discOpts.Inputs, "labels": discOpts.Labels, "practice": []string{}, "exam": []string{}}
	if discOpts.Table != nil {
		tasks = project.Object{"path": discOpts.TablePath, "table": discOpts.Table, "practice": []string{}, "exam": []string{}}
	}
	draft := project.Object{
		"format": 2, "name": name, "mode": "paired",
		"tasks":      tasks,
		"materials":  project.Object{"paths": []string{}},
		"agent":      project.Object{"runtime": "@" + agent, "model": model, "editable": []string{"@task"}, "env": project.Object{}},
		"evaluation": project.Object{"rule": "", "artifact": "result.json", "wrong": "", "scores": []int{}},
		"developer":  project.Object{"product": "claude-code", "model": model, "hours": 0.5, "requests": 40},
	}
	contract := project.Object{
		"program": agent, "grader": `python3 SCORER LABEL OUTPUT -> {"score": number}`,
		"reference": "label file itself", "wrong": "required: valid format but incorrect content",
		"agent_args": []string{}, "grader_args": []string{"{label}", "{submission}"},
		"scores": []string{"reference", "wrong", "empty"}, "model_env": "url, key, model: names only",
	}
	issues = append(issues, project.Object{
		"code": "SCORING_RULE_REQUIRED", "path": "evaluation.rule",
		"message": "Identify the fixed scorer. Do not invent a scoring rule.", "requires_user": true,
	})
	return project.Object{
		"stage": "connect", "created": false, "ready": false, "plan_id": nil, "evaluation_id": nil,
		"site": siteVal, "draft": draft, "contract": contract, "issues": issues,
		"candidates":       project.Object{"programs": []string{}, "graders": []string{}, "editable": []string{}, "labels": []string{}, "inputs": []string{}, "materials": []string{}},
		"available_agents": []string{}, "cases": []string{}, "unselected": []string{},
		"next_action": "request_scoring_rule",
	}
}

func applyAgentProduct(row project.Object, root, given, agent string) error {
	var station *site.Site
	if sitePath, found, err := site.Find(root, given, false); err != nil {
		return err
	} else if found {
		station, err = site.Load(sitePath)
		if err != nil {
			return err
		}
		row["site"] = sitePath
	}
	available, problems := availableProducts(station)
	row["available_agents"] = available
	draft, _ := row["draft"].(project.Object)
	agentSec, _ := draft["agent"].(project.Object)
	if agentSec != nil {
		agentSec["runtime"] = "@" + agent
		agentSec["env"] = project.Object{}
		if ed, _ := agentSec["editable"].([]string); len(ed) == 0 {
			agentSec["editable"] = []string{"@task"}
		}
	}
	if dev, _ := draft["developer"].(project.Object); dev != nil {
		if p, _ := dev["product"].(string); p == "" || p == "portable" {
			if slices.Contains(available, "claude-code") {
				dev["product"] = "claude-code"
			} else {
				dev["product"] = agent
			}
		}
	}
	if contract, ok := row["contract"].(project.Object); ok {
		contract["program"] = agent
		contract["agent_args"] = []string{}
	}
	issues := rowIssues(row)
	tasksSec, _ := draft["tasks"].(project.Object)
	hasInputs := false
	if tasksSec != nil {
		p, _ := tasksSec["path"].(string)
		l, _ := tasksSec["labels"].(string)
		tbl := tasksSec["table"]
		hasInputs = p != "" && (l != "" || tbl != nil)
	}
	hasEditable := agentSec != nil && len(toStrings(agentSec["editable"])) > 0
	if hasInputs && hasEditable {
		filtered := make([]project.Object, 0, len(issues))
		for _, iss := range issues {
			if iss["code"] == "PROGRAM_INPUT_REQUIRED" && iss["path"] == "draft" {
				continue
			}
			filtered = append(filtered, iss)
		}
		issues = filtered
		delete(row, "agent_options")
	}
	hasProductIssue := false
	for _, iss := range issues {
		if iss["code"] == "PRODUCT_REQUIRED" {
			hasProductIssue = true
		}
	}
	if !slices.Contains(available, agent) && !hasProductIssue {
		msg := fmt.Sprintf("Register the built-in %s runtime in the site.", agent)
		if detail := problems[agent]; detail != "" {
			msg = fmt.Sprintf("Register the built-in %s runtime in the site (%s).", agent, detail)
		}
		issues = append(issues, project.Object{
			"code": "PRODUCT_REQUIRED", "path": "agent.runtime", "message": msg, "requires_user": false,
		})
	}
	row["issues"] = issues
	if len(issues) == 0 {
		row["next_action"] = "confirm_inputs"
	} else if issues[0]["code"] == "SCORING_RULE_REQUIRED" {
		row["next_action"] = "request_scoring_rule"
	} else {
		row["next_action"] = "complete_inputs"
	}
	return nil
}

func pathsDisjoint(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a != b && !strings.HasPrefix(a, b+string(filepath.Separator)) && !strings.HasPrefix(b, a+string(filepath.Separator))
}

func validateHandoffInclude(root, name string, protected []string, sitePath string) (string, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) == "." || slices.Contains(strings.Split(name, "/"), "..") {
		return "", fmt.Errorf("invalid --include path: %s", name)
	}
	clean := filepath.Clean(name)
	parts := strings.Split(clean, string(filepath.Separator))
	for _, seg := range parts {
		if strings.HasPrefix(seg, ".") {
			return "", fmt.Errorf("refusing hidden path in handoff: %s", name)
		}
		if slices.Contains(handoffProtectedDirs, strings.ToLower(seg)) {
			return "", fmt.Errorf("refusing protected path in handoff: %s", name)
		}
	}
	base := strings.ToLower(filepath.Base(clean))
	if strings.HasPrefix(base, ".env.") || slices.Contains(handoffCredentialFiles, base) {
		return "", fmt.Errorf("refusing credential file in handoff: %s", name)
	}
	full := filepath.Join(root, clean)
	actual, err := filepath.EvalSymlinks(full)
	if err != nil || actual != full {
		return "", fmt.Errorf("missing or linked --include path: %s", name)
	}
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("--include must be a regular file: %s", name)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return "", fmt.Errorf("refusing hardlinked file in handoff: %s", name)
	}
	for _, priv := range protected {
		if priv != "" && !pathsDisjoint(full, filepath.Join(root, priv)) {
			return "", fmt.Errorf("private data and handoff overlap: %s", name)
		}
	}
	if sitePath != "" && !pathsDisjoint(full, sitePath) {
		return "", fmt.Errorf("site and handoff overlap: %s", name)
	}
	return full, nil
}

func exportHandoff(root string, row project.Object, destination string, includes []string) (project.Object, error) {
	if _, ok := row["contract"]; !ok {
		return nil, errors.New("Handoff needs paired inputs or a mapped table.")
	}
	draft, _ := row["draft"].(project.Object)
	tasks, _ := draft["tasks"].(project.Object)
	tPath, _ := tasks["path"].(string)
	tLabels, _ := tasks["labels"].(string)
	tTable, hasTable := tasks["table"].(*project.Table)
	if tPath == "" || (tLabels == "" && (!hasTable || tTable == nil)) {
		return nil, errors.New("Identify the input and label roots before sharing any files.")
	}
	if destination == "~" || strings.HasPrefix(destination, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		destination = filepath.Join(home, destination[1:])
	}
	dest, err := filepath.Abs(destination)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = root
	}
	if !pathsDisjoint(realRoot, dest) {
		return nil, errors.New("operator handoff must be outside the project directory")
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("Handoff requires a new directory under a real, existing parent.")
	}
	parent := filepath.Dir(dest)
	parentInfo, err := os.Lstat(parent)
	if err != nil || !parentInfo.IsDir() {
		return nil, errors.New("Handoff requires a new directory under a real, existing parent.")
	}
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil || realParent != parent {
		return nil, errors.New("Handoff requires a new directory under a real, existing parent.")
	}
	protected := []string{tPath, tLabels}
	if hasTable && tTable != nil && tTable.Reserved != "" {
		protected = append(protected, tTable.Reserved)
	}
	sitePath, _ := row["site"].(string)
	approved := make([]struct{ rel, src string }, 0, len(includes))
	included := make([]string, 0, len(includes))
	for _, name := range includes {
		src, err := validateHandoffInclude(realRoot, name, protected, sitePath)
		if err != nil {
			return nil, err
		}
		clean := filepath.Clean(name)
		approved = append(approved, struct{ rel, src string }{clean, src})
		included = append(included, clean)
	}
	ctxObj := project.Object{
		"contract":         row["contract"],
		"candidates":       row["candidates"],
		"available_agents": row["available_agents"],
		"unselected":       row["unselected"],
		"included":         included,
		"instructions": "Return draft.json for human review. Do not run files. " +
			"Use only the supplied scoring rule. Ask for missing decisions. No run is authorized.",
	}
	if err := os.Mkdir(dest, 0o700); err != nil {
		return nil, err
	}
	writeJSON := func(name string, v any) error {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dest, name), append(b, '\n'), 0o600)
	}
	if err := writeJSON("draft.json", draft); err != nil {
		return nil, err
	}
	if err := writeJSON("context.json", ctxObj); err != nil {
		return nil, err
	}
	for _, item := range approved {
		raw, err := os.ReadFile(item.src)
		if err != nil {
			return nil, err
		}
		target := filepath.Join(dest, "public", item.rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			return nil, err
		}
	}
	return project.Object{
		"stage": "connect", "created": false, "ready": false, "handoff": dest,
		"included": included, "issues": []project.Object{}, "next_action": "review_returned_draft",
	}, nil
}

func toStrings(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

func joinOrNone(values []string) string {
	if len(values) == 0 {
		return "none found"
	}
	return strings.Join(values, " ")
}

func describeConnect(row project.Object) string {
	if handoff, ok := row["handoff"].(string); ok && handoff != "" {
		return "Operator handoff: " + handoff + "\nShare only this folder. Review the returned draft before --check."
	}
	var lines []string
	if _, paired := row["contract"]; paired {
		draft, _ := row["draft"].(project.Object)
		agent, _ := draft["agent"].(project.Object)
		tasks, _ := draft["tasks"].(project.Object)
		grade, _ := draft["evaluation"].(project.Object)
		mats, _ := draft["materials"].(project.Object)
		entry, _ := agent["runtime"].(string)
		artifact, _ := grade["artifact"].(string)
		editable := toStrings(agent["editable"])
		lines = append(lines, "Paired cases (read only). Confirm these commands and groups:")
		if strings.HasPrefix(entry, "@") {
			lines = append(lines, fmt.Sprintf("  Agent: %s with input.txt -> %s", entry[1:], artifact))
		} else {
			lines = append(lines, fmt.Sprintf("  python3 %s %s INPUT %s", entry, strings.Join(editable, " "), artifact))
		}
		rule, _ := grade["rule"].(string)
		if strings.HasSuffix(rule, ".score.json") {
			lines = append(lines, "  Built-in scoring rule: "+rule)
		} else {
			lines = append(lines, fmt.Sprintf("  python3 %s LABEL %s -> JSON score", rule, artifact))
		}
		mapping := tasks["labels"]
		if t, ok := tasks["table"]; ok && t != nil {
			mapping = t
		}
		lines = append(lines, fmt.Sprintf("  Inputs: %v; label = reference; mapping: %v", tasks["path"], mapping))
		practice := toStrings(tasks["practice"])
		exam := toStrings(tasks["exam"])
		lines = append(lines, fmt.Sprintf("  Practice (%d): %s", len(practice), strings.Join(practice, " ")))
		lines = append(lines, fmt.Sprintf("  Reserved (%d): %s", len(exam), strings.Join(exam, " ")))
		lines = append(lines, "  Editable: "+strings.Join(editable, ", "))
		lines = append(lines, "  Materials: "+strings.Join(toStrings(mats["paths"]), ", "))
		lines = append(lines, fmt.Sprintf("  Model variable names: %v", agent["env"]))
		lines = append(lines, "  No timer yet. optimize defaults to 30 min after approval, 40 development requests.")
		if unsel := toStrings(row["unselected"]); len(unsel) > 0 {
			lines = append(lines, "Not selected: "+strings.Join(unsel, ", "))
		}
	} else if cands, ok := row["candidates"].(project.Object); ok {
		lines = append(lines, "File program discovery (read only). Candidates, not approvals:")
		for _, k := range []string{"programs", "rules", "graders", "samples", "artifacts", "editable"} {
			lines = append(lines, fmt.Sprintf("  %s: %s", k, joinOrNone(toStrings(cands[k]))))
		}
		lines = append(lines, "  cases: "+joinOrNone(toStrings(row["cases"])))
		lines = append(lines, "Confirm the rule, commands, editable paths, split, sample scores, models and budget.")
	} else if created, _ := row["created"].(bool); created {
		lines = append(lines, "Created project.toml. No task or model has run.")
	} else if row["next_action"] == "plan" {
		lines = append(lines, "Kept existing project.toml.")
	} else {
		lines = append(lines, "No project created.")
	}
	issues := rowIssues(row)
	for _, iss := range issues {
		lines = append(lines, fmt.Sprintf("%v [%v]: %v", iss["code"], iss["path"], iss["message"]))
	}
	if len(issues) > 0 {
		lines = append(lines, "Next: resolve the missing inputs above, then repeat connect.")
	}
	return strings.Join(lines, "\n")
}

func promptValue(r *bufio.Reader, label, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(os.Stderr, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(os.Stderr, "%s: ", label)
	}
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	val := strings.TrimSpace(line)
	if val == "" {
		return def, nil
	}
	return val, nil
}

func parseThreeScores(text string) ([]float64, error) {
	parts := strings.Fields(text)
	if len(parts) != 3 {
		return nil, errors.New("Enter three finite scores. Reference must beat both wrong and empty.")
	}
	out := make([]float64, 3)
	for i, p := range parts {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errors.New("Enter three finite scores. Reference must beat both wrong and empty.")
		}
		out[i] = v
	}
	if out[0] <= math.Max(out[1], out[2]) {
		return nil, errors.New("Enter three finite scores. Reference must beat both wrong and empty.")
	}
	return out, nil
}

func runConnectApplyText(root, given string, row project.Object, deadline int64) int {
	if issues := rowIssues(row); len(issues) > 0 {
		fmt.Println(describeConnect(row))
		return 1
	}
	fmt.Println(describeConnect(row))
	reader := bufio.NewReader(os.Stdin)
	draft, _ := row["draft"].(project.Object)
	agent, _ := draft["agent"].(project.Object)
	grade, _ := draft["evaluation"].(project.Object)
	dev, _ := draft["developer"].(project.Object)
	if _, paired := row["contract"]; paired {
		defModel, _ := agent["model"].(string)
		model, err := promptValue(reader, "Model for both roles", defModel)
		if err != nil || model == "" {
			return emitConnectErr(false, errors.New("Cancelled. No project created."))
		}
		agent["model"], dev["model"] = model, model
		defWrong, _ := grade["wrong"].(string)
		wrong, err := promptValue(reader, "Wrong submission (file or directory by ID)", defWrong)
		if err != nil {
			return emitConnectErr(false, errors.New("Cancelled. No project created."))
		}
		grade["wrong"] = wrong
		for {
			rawScores, err := promptValue(reader, "Expected scores: reference wrong empty", "")
			if err != nil {
				return emitConnectErr(false, errors.New("Cancelled. No project created."))
			}
			scores, perr := parseThreeScores(rawScores)
			if perr == nil {
				grade["scores"] = scores
				break
			}
			fmt.Fprintln(os.Stderr, perr)
		}
	}
	if deadline != 0 {
		draft["deadline"] = deadline
	}
	raw, err := json.MarshalIndent(draft, "", "  ")
	if err != nil {
		return emitConnectErr(false, err)
	}
	ctx, cancel := window.Bound(context.Background(), deadline)
	defer cancel()
	preview, _, err := project.ConnectUntil(ctx, root, given, bytes.NewReader(raw), false, deadline)
	if err != nil {
		return emitConnectErr(false, err)
	}
	if preview == nil {
		return emitConnectErr(false, errors.New("Unsupported project draft configuration; check project.toml fields against hb-host guide."))
	}
	fmt.Println(string(raw))
	if deadline != 0 {
		fmt.Println("Stop time (UTC): " + window.Text(deadline))
	}
	ans, err := promptValue(reader, "Create project.toml only? [y/N]", "")
	if err != nil {
		return emitConnectErr(false, errors.New("Cancelled. No project created."))
	}
	if lower := strings.ToLower(ans); lower != "y" && lower != "yes" {
		fmt.Println("No project created.")
		return 0
	}
	res, _, err := project.ConnectUntil(ctx, root, given, bytes.NewReader(raw), true, deadline)
	if err != nil {
		return emitConnectErr(false, err)
	}
	if res == nil {
		return emitConnectErr(false, errors.New("Unsupported project draft configuration; check project.toml fields against hb-host guide."))
	}
	fmt.Println("Created project.toml. No task or model has run.")
	return 0
}
