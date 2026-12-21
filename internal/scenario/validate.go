package scenario

import (
	"encoding/json"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func pyListSorted(items []string) string {
	cp := slices.Clone(items)
	slices.Sort(cp)
	return pyList(cp)
}

func hasExactKeys(m map[string]any, keys []string) bool {
	if len(m) != len(keys) {
		return false
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}

func inSlice(s []string, target string) bool {
	return slices.Contains(s, target)
}

func parseTasks(raw any, root string) (map[string]Task, []string, error) {
	entries, ok := raw.([]any)
	if !ok || len(entries) == 0 {
		return nil, nil, fail("tasks: must be a non-empty list")
	}
	tasks := make(map[string]Task, len(entries))
	order := make([]string, 0, len(entries))
	for _, item := range entries {
		var entry map[string]any
		switch v := item.(type) {
		case string:
			entry = map[string]any{"id": v}
		case map[string]any:
			for k := range v {
				if k != "id" && k != "group" && k != "files" {
					return nil, nil, fail("tasks: bad entry %s", pyRepr(item))
				}
			}
			entry = v
		default:
			return nil, nil, fail("tasks: bad entry %s", pyRepr(item))
		}
		tid, ok := entry["id"].(string)
		if !ok || !taskID.MatchString(tid) {
			return nil, nil, fail("tasks: bad id %s (letters, digits, '.', '_', '-')", pyRepr(entry["id"]))
		}
		if _, exists := tasks[tid]; exists {
			return nil, nil, fail("tasks: duplicate id %s", pyRepr(tid))
		}
		group := tid
		if gRaw, hasGroup := entry["group"]; hasGroup {
			g, ok := gRaw.(string)
			if !ok || g == "" {
				return nil, nil, fail("tasks: %s: bad group %s", tid, pyRepr(gRaw))
			}
			group = g
		}
		var files string
		if fRaw, hasFiles := entry["files"]; hasFiles && fRaw != nil {
			rel, ok := fRaw.(string)
			if !ok {
				return nil, nil, fail("tasks: %s: files must be a path", tid)
			}
			resolved := resolveRelative(root, rel)
			info, err := os.Stat(resolved)
			if err != nil || !info.IsDir() {
				return nil, nil, fail("tasks: %s: files directory %s not found", tid, resolved)
			}
			files = resolved
		}
		tasks[tid] = Task{ID: tid, Group: group, Files: files}
		order = append(order, tid)
	}
	return tasks, order, nil
}

func resolveSplit(raw any, tasks map[string]Task, order []string, trial bool) ([]string, []string, error) {
	if trial && len(order) == 1 {
		if m, ok := raw.(map[string]any); ok && hasExactKeys(m, []string{"practice", "exam"}) {
			p, pOK := m["practice"].([]any)
			e, eOK := m["exam"].([]any)
			if pOK && eOK && len(p) == 1 && len(e) == 0 && p[0] == order[0] {
				return []string{order[0]}, nil, nil
			}
		}
	}
	return parseSplit(raw, tasks, order)
}

func parseSplit(raw any, tasks map[string]Task, order []string) ([]string, []string, error) {
	split, ok := raw.(map[string]any)
	if !ok || !hasExactKeys(split, []string{"practice", "exam"}) {
		return nil, nil, fail("split: must have exactly the keys 'practice' and 'exam'")
	}
	seen := make(map[string]string, len(tasks))
	sides := map[string][]string{}
	for _, side := range []string{"practice", "exam"} {
		rawIDs, ok := split[side].([]any)
		if !ok || len(rawIDs) == 0 {
			return nil, nil, fail("split: %s must be a non-empty list of task ids", side)
		}
		ids := make([]string, 0, len(rawIDs))
		for _, item := range rawIDs {
			tid, ok := item.(string)
			if !ok {
				return nil, nil, fail("split: %s: unknown task %s", side, pyRepr(item))
			}
			if _, exists := tasks[tid]; !exists {
				return nil, nil, fail("split: %s: unknown task %s", side, pyRepr(tid))
			}
			if _, dup := seen[tid]; dup {
				return nil, nil, fail("split: task %s listed twice", pyRepr(tid))
			}
			seen[tid] = side
			ids = append(ids, tid)
		}
		sides[side] = ids
	}
	var leftOut []string
	for _, tid := range order {
		if _, exists := seen[tid]; !exists {
			leftOut = append(leftOut, tid)
		}
	}
	if len(leftOut) > 0 {
		return nil, nil, fail("split: tasks on neither side: %s", pyList(leftOut))
	}
	sidesOfGroup := map[string]map[string]bool{}
	for tid, side := range seen {
		g := tasks[tid].Group
		if sidesOfGroup[g] == nil {
			sidesOfGroup[g] = map[string]bool{}
		}
		sidesOfGroup[g][side] = true
	}
	var torn []string
	for g, s := range sidesOfGroup {
		if len(s) > 1 {
			torn = append(torn, g)
		}
	}
	if len(torn) > 0 {
		return nil, nil, fail("split: related tasks on both sides, groups %s", pyListSorted(torn))
	}
	return sides["practice"], sides["exam"], nil
}

func checkNoSharedFiles(tasks map[string]Task, practice, exam []string, root string) error {
	var examFiles []string
	for _, tid := range exam {
		if f := tasks[tid].Files; f != "" {
			examFiles = append(examFiles, f)
		}
	}
	for _, tid := range practice {
		f := tasks[tid].Files
		if f == "" {
			continue
		}
		if f == root || isAncestor(f, root) {
			return fail("tasks: %s: files %s contains the scenario directory", tid, f)
		}
		for _, g := range examFiles {
			if f == g || isAncestor(f, g) || isAncestor(g, f) {
				return fail("tasks: %s: files %s overlaps exam files %s", tid, f, g)
			}
		}
	}
	return nil
}

func parseCommands(raw any) (map[string][]string, error) {
	cmds, ok := raw.(map[string]any)
	if !ok {
		return nil, fail("commands: must have the keys %s, optionally %s",
			pyList(requiredCommands), pyList(optionalCommands))
	}
	for _, req := range requiredCommands {
		if _, exists := cmds[req]; !exists {
			return nil, fail("commands: must have the keys %s, optionally %s",
				pyList(requiredCommands), pyList(optionalCommands))
		}
	}
	for k := range cmds {
		if !inSlice(requiredCommands, k) && !inSlice(optionalCommands, k) {
			return nil, fail("commands: must have the keys %s, optionally %s",
				pyList(requiredCommands), pyList(optionalCommands))
		}
	}
	out := make(map[string][]string, len(cmds))
	for name, v := range cmds {
		items, ok := v.([]any)
		if !ok || len(items) == 0 {
			return nil, fail("commands: %s must be a non-empty list of strings", name)
		}
		argv := make([]string, len(items))
		for i, a := range items {
			s, ok := a.(string)
			if !ok || s == "" {
				return nil, fail("commands: %s must be a non-empty list of strings", name)
			}
			argv[i] = s
		}
		out[name] = argv
	}
	return out, nil
}

func checkScoreSpec(raw any) error {
	bad := fail(`score: must be {"file": <relative path in the score output>, "key": <optional dotted key into that JSON file>}`)
	spec, ok := raw.(map[string]any)
	if !ok {
		return bad
	}
	for k := range spec {
		if k != "file" && k != "key" {
			return bad
		}
	}
	f, ok := spec["file"].(string)
	if !ok || f == "" || filepath.IsAbs(f) || hasDotDotPart(f) {
		return bad
	}
	if keyRaw, hasKey := spec["key"]; hasKey {
		key, ok := keyRaw.(string)
		if !ok || key == "" {
			return bad
		}
	}
	return nil
}

func hasDotDotPart(p string) bool {
	return slices.Contains(strings.Split(p, string(filepath.Separator)), "..") ||
		slices.Contains(strings.Split(p, "/"), "..")
}

func parseLimits(raw any) (map[string]any, error) {
	limits, ok := raw.(map[string]any)
	if !ok || !hasExactKeys(limits, limitKeys) {
		return nil, fail("limits: must have exactly the keys %s", pyList(limitKeys))
	}
	out := make(map[string]any, len(limits))
	for k, v := range limits {
		if k == "parallel_runs" {
			n, ok := positiveIntAny(v)
			if !ok {
				return nil, fail("limits: parallel_runs must be a positive integer")
			}
			out[k] = n
			continue
		}
		if strings.HasSuffix(k, "_seconds") {
			if v == nil {
				out[k] = nil
				continue
			}
			f, ok := positiveNumberAny(v)
			if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, fail("limits: %s must be a positive number of seconds or null", k)
			}
			out[k] = f
			continue
		}
		if v == nil {
			out[k] = map[string]int{}
			continue
		}
		budget, ok := v.(map[string]any)
		if !ok {
			return nil, fail("limits: %s must map some of %s to positive integers (or be null)", k, pyList(capKeys))
		}
		parsed := make(map[string]int, len(budget))
		for ck, cv := range budget {
			if !inSlice(capKeys, ck) {
				return nil, fail("limits: %s must map some of %s to positive integers (or be null)", k, pyList(capKeys))
			}
			n, ok := positiveIntAny(cv)
			if !ok {
				return nil, fail("limits: %s must map some of %s to positive integers (or be null)", k, pyList(capKeys))
			}
			parsed[ck] = n
		}
		out[k] = parsed
	}
	return out, nil
}

func positiveNumberAny(value any) (float64, bool) {
	switch v := value.(type) {
	case json.Number:
		return positiveNumber(v)
	case int:
		return float64(v), v > 0
	case int64:
		return float64(v), v > 0
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
	default:
		return 0, false
	}
}

func positiveIntAny(value any) (int, bool) {
	switch v := value.(type) {
	case json.Number:
		return positiveInt(v)
	case int:
		return v, v > 0
	case int64:
		if v <= 0 || int64(int(v)) != v {
			return 0, false
		}
		return int(v), true
	default:
		return 0, false
	}
}

var (
	modelRequired = map[string]string{
		"solver": "str", "developer": "str", "upstream_url": "str", "upstream_key_env": "str",
	}
	modelOptional = map[string]string{
		"upstream_auth_header": "str", "upstream_auth_prefix": "str",
		"developer_upstream_url": "str", "developer_upstream_key_env": "str",
		"developer_upstream_auth_header": "str", "developer_upstream_auth_prefix": "str",
		"listen_host": "str", "listen_port": "int", "url_host": "str",
	}
	developerOptional = map[string]string{
		"image": "str", "python": "str", "memory": "str", "cpus": "num",
		"pids_limit": "int", "product": "str", "adapter": "str",
		"method": "str", "method_id": "str", "delivery_check": "str",
		"product_runtime": "str", "product_runtime_sha256": "str",
	}
)

func parseModels(raw any) (map[string]any, error) {
	models, ok := raw.(map[string]any)
	if !ok {
		return nil, fail("models: must be an object")
	}
	var missing, unknown []string
	for k := range modelRequired {
		if _, exists := models[k]; !exists {
			missing = append(missing, k)
		}
	}
	for k := range models {
		if _, req := modelRequired[k]; !req {
			if _, opt := modelOptional[k]; !opt {
				unknown = append(unknown, k)
			}
		}
	}
	if len(missing) > 0 || len(unknown) > 0 {
		return nil, fail("models: missing %s, unknown %s", pyListSorted(missing), pyListSorted(unknown))
	}
	for k, v := range models {
		kind := modelRequired[k]
		if kind == "" {
			kind = modelOptional[k]
		}
		if kind == "str" {
			s, ok := v.(string)
			allowEmpty := k == "upstream_auth_prefix" || k == "developer_upstream_auth_prefix"
			if !ok || (s == "" && !allowEmpty) {
				return nil, fail("models: %s must be a str", k)
			}
		} else {
			if _, ok := anyInt(v); !ok {
				return nil, fail("models: %s must be a int", k)
			}
		}
	}
	return maps.Clone(models), nil
}

func parseDeveloper(raw any, root string) (map[string]any, error) {
	dev, ok := raw.(map[string]any)
	if !ok {
		return nil, fail("developer: must have 'command' and optionally %s", pyListSorted(mapsKeys(developerOptional)))
	}
	for k := range dev {
		if k != "command" && developerOptional[k] == "" {
			return nil, fail("developer: must have 'command' and optionally %s", pyListSorted(mapsKeys(developerOptional)))
		}
	}
	cmdRaw, ok := dev["command"].([]any)
	if !ok || len(cmdRaw) == 0 {
		return nil, fail("developer: command must be a non-empty list of strings")
	}
	for _, a := range cmdRaw {
		if s, ok := a.(string); !ok || s == "" {
			return nil, fail("developer: command must be a non-empty list of strings")
		}
	}
	for k, kind := range developerOptional {
		v, exists := dev[k]
		if !exists {
			continue
		}
		switch kind {
		case "str":
			if _, ok := v.(string); !ok {
				return nil, fail("developer: %s has the wrong type", k)
			}
		case "int":
			if _, ok := anyInt(v); !ok {
				return nil, fail("developer: %s has the wrong type", k)
			}
		case "num":
			if _, ok := jsonNumber(v); !ok {
				return nil, fail("developer: %s has the wrong type", k)
			}
		}
	}
	if p, exists := dev["product"]; exists && p == "" {
		return nil, fail("developer: product must be a non-empty string")
	}
	if dc, exists := dev["delivery_check"]; exists && dc != "static" && dc != "trial" {
		return nil, fail("developer: delivery_check must be static or trial")
	}
	if relRaw, exists := dev["adapter"]; exists {
		rel := relRaw.(string)
		if rel == "" {
			return nil, fail("developer: adapter must be a non-empty path")
		}
		adapter := resolveRelative(root, rel)
		info, err := os.Stat(adapter)
		prodInfo, prodErr := os.Stat(filepath.Join(adapter, "product.json"))
		if !isAncestor(root, adapter) || err != nil || !info.IsDir() || prodErr != nil || !prodInfo.Mode().IsRegular() {
			return nil, fail("developer: adapter %s must be a folder with product.json inside the scenario directory", pyQuote(rel))
		}
	}
	return maps.Clone(dev), nil
}

func parseExam(raw any, root string) (map[string]any, error) {
	exam, ok := raw.(map[string]any)
	if !ok {
		return nil, fail("exam: must have the keys %s, optionally %s",
			pyList(examKeys), pyList([]string{"without_model"}))
	}
	for _, k := range examKeys {
		if _, exists := exam[k]; !exists {
			return nil, fail("exam: must have the keys %s, optionally %s",
				pyList(examKeys), pyList([]string{"without_model"}))
		}
	}
	for k := range exam {
		if !inSlice(examKeys, k) && !examOptional[k] {
			return nil, fail("exam: must have the keys %s, optionally %s",
				pyList(examKeys), pyList([]string{"without_model"}))
		}
	}
	if wm, exists := exam["without_model"]; exists {
		if _, ok := wm.(bool); !ok {
			return nil, fail("exam: without_model must be true or false")
		}
	}
	compareRaw, ok := exam["compare"].(map[string]any)
	if !ok {
		return nil, fail("exam: compare must map names to harness folders")
	}
	folders := make(map[string]string, len(compareRaw))
	for name, relRaw := range compareRaw {
		if !taskID.MatchString(name) || name == Delivered || name == WithoutModel {
			return nil, fail("exam: compare: bad name %s (letters, digits, '.', '_', '-'; '%s' and '%s' are taken by the delivered harness)",
				pyQuote(name), Delivered, WithoutModel)
		}
		rel, ok := relRaw.(string)
		if !ok || rel == "" {
			return nil, fail("exam: compare: %s must be a path", name)
		}
		path := resolveRelative(root, rel)
		if !isAncestor(root, path) {
			return nil, fail("exam: compare: %s: %s is not inside the scenario directory", name, path)
		}
		folders[name] = path
	}
	repeats, ok := positiveInt(exam["repeats"])
	if !ok {
		return nil, fail("exam: repeats must be a positive integer")
	}
	agg, ok := exam["aggregate"].(string)
	if !ok || !validAggregates[agg] {
		return nil, fail("exam: aggregate must be one of ['mean', 'median', 'min', 'max', 'sum']")
	}
	fs, ok := jsonNumber(exam["failure_score"])
	if !ok || math.IsNaN(fs) || math.IsInf(fs, 0) {
		return nil, fail("exam: failure_score must be a number")
	}
	reruns, ok := nonNegativeInt(exam["invalid_reruns"])
	if !ok {
		return nil, fail("exam: invalid_reruns must be an integer, 0 or more")
	}
	uses, ok := positiveInt(exam["uses"])
	if !ok {
		return nil, fail("exam: uses must be a positive integer")
	}
	out := maps.Clone(exam)
	out["compare"] = folders
	out["repeats"] = repeats
	out["failure_score"] = fs
	out["invalid_reruns"] = reruns
	out["uses"] = uses
	return out, nil
}

func parseSolverSettings(raw any) (map[string]string, error) {
	if raw == nil {
		return map[string]string{}, nil
	}
	settings, ok := raw.(map[string]any)
	if !ok {
		return nil, fail("solver_settings: must map names (letters, digits, '_', not starting with a digit) to strings")
	}
	out := make(map[string]string, len(settings))
	for k, v := range settings {
		s, ok := v.(string)
		if !ok || !settingName.MatchString(k) {
			return nil, fail("solver_settings: must map names (letters, digits, '_', not starting with a digit) to strings")
		}
		out[k] = s
	}
	return out, nil
}

func checkHarness(raw any, root string) (string, error) {
	rel, ok := raw.(string)
	if !ok {
		return "", fail("initial_harness: must be a path")
	}
	return checkHarnessAt(resolveRelative(root, rel), "initial_harness")
}

func checkHarnessAt(path, what string) (string, error) {
	start := filepath.Join(path, StartName)
	if !executableFile(start) {
		return "", fail("%s: %s missing or not executable", what, start)
	}
	return path, nil
}
