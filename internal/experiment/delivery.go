package experiment

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

// deliveryUsage keeps the README wording and delivery.json usage identical.
func deliveryUsage(report, program Object) (string, error) {
	if program != nil && program["mode"] == "benchmark" {
		return "Pass harness/ as the benchmark solver harness snapshot (or reference it in comparisons.toml). Restore the original harness to roll back.", nil
	}
	if program == nil && report["outcome"] != nil && report["outcome"].(Object)["id"] == plan.ScenarioExperimentID {
		return "Pass harness/ (with executable harness/start and MANIFEST.md) as the solver harness directory. Restore the original harness to roll back.", nil
	}
	editable, _ := program["editable"].([]any)
	entry, _ := program["entry"].(string)
	positions, _ := program["harness_args"].([]any)
	fileProgram := program["mode"] == nil && filepath.IsLocal(entry) && entry != "." && len(positions) > 0
	paired := program["mode"] == "paired" && (entry == "@portable" && len(editable) == 1 || filepath.Ext(entry) == ".py" && filepath.IsLocal(entry))
	if len(editable) == 0 || !paired && !fileProgram {
		return "", errors.New("export this program using its original engine")
	}
	usage := fmt.Sprintf("Use harness/%s as the solver prompt. Restore the original prompt to roll back.", editable[0])
	if fileProgram {
		usage = fmt.Sprintf("Run the original %s with {harness} replaced by the absolute path to harness/ in argument positions %v. Restore the original arguments to roll back.", entry, positions)
	} else if entry != "@portable" {
		target := "harness/" + fmt.Sprint(editable[0])
		args, _ := program["args"].([]any)
		for _, arg := range args {
			if arg == "{harness}" {
				target = "harness/"
			}
		}
		usage = fmt.Sprintf("Run the original %s with %s at harness argument positions %v. Restore the original arguments to roll back.", entry, target, program["harness_args"])
	}
	return usage, nil
}

func deliveryEntry(report, program Object) string {
	if program != nil {
		if entry, ok := program["entry"].(string); ok && entry != "" {
			return entry
		}
	}
	if outcome, ok := report["outcome"].(Object); ok && outcome["id"] == plan.ScenarioExperimentID {
		return "start"
	}
	return "start"
}

type deliveryRecord struct {
	seq  int
	kind string
	data Object
}

func readDeliveryLedger(state string) ([]deliveryRecord, error) {
	out := []deliveryRecord{}
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(e ledger.Record) error {
		decoded, err := identity.Decode(e.Data)
		if err != nil {
			return err
		}
		data, ok := decoded.(Object)
		if !ok {
			return errors.New("invalid ledger payload")
		}
		out = append(out, deliveryRecord{e.Seq, e.Kind, data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type deliveryVersion struct {
	version string
	hash    string
	parent  string
	record  int
}

// deliveryVersions merges the ledger's save order with version metadata. The
// repository allocates version numbers monotonically, so numeric order gives a
// stable fallback parent chain when older records did not record a parent.
func deliveryVersions(state string, records []deliveryRecord) []deliveryVersion {
	byName := map[string]deliveryVersion{}
	for _, r := range records {
		if r.kind != "harness_saved" {
			continue
		}
		version, _ := r.data["version"].(string)
		if !versionName.MatchString(version) || byName[version].version != "" {
			continue
		}
		hash, _ := r.data["hash"].(string)
		parent, _ := r.data["parent"].(string)
		byName[version] = deliveryVersion{version: version, hash: hash, parent: parent, record: r.seq}
	}
	entries, _ := os.ReadDir(filepath.Join(state, "harness/versions"))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || entry.IsDir() {
			continue
		}
		version := strings.TrimSuffix(name, ".json")
		if !versionName.MatchString(version) {
			continue
		}
		meta := readDeliveryVersionMeta(state, version)
		item, found := byName[version]
		if !found {
			item = deliveryVersion{version: version, record: -1}
		}
		if item.hash == "" {
			item.hash, _ = meta["hash"].(string)
		}
		if item.parent == "" {
			item.parent, _ = meta["parent"].(string)
		}
		byName[version] = item
	}
	out := make([]deliveryVersion, 0, len(byName))
	for _, item := range byName {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		return deliveryVersionNumber(out[i].version) < deliveryVersionNumber(out[j].version)
	})
	return out
}

func deliveryVersionNumber(version string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(version, "v"))
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return n
}

func readDeliveryVersionMeta(state, version string) Object {
	path := filepath.Join(state, "harness/versions", version+".json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	value, err := identity.Decode(raw)
	if err != nil {
		return nil
	}
	meta, _ := value.(Object)
	return meta
}

func deliveryParents(versions []deliveryVersion, candidate string) []string {
	byName := map[string]deliveryVersion{}
	for _, item := range versions {
		byName[item.version] = item
	}
	index := map[string]int{}
	for i, item := range versions {
		index[item.version] = i
	}
	parentOf := func(version string) string {
		if item, ok := byName[version]; ok && versionName.MatchString(item.parent) && item.parent != version {
			return item.parent
		}
		i, ok := index[version]
		if ok && i > 0 {
			return versions[i-1].version
		}
		return ""
	}
	chain := []string{}
	seen := map[string]bool{candidate: true}
	for current := candidate; ; {
		parent := parentOf(current)
		if parent == "" || seen[parent] {
			break
		}
		chain = append(chain, parent)
		seen[parent] = true
		current = parent
		if len(chain) > len(versions)+1 {
			break
		}
	}
	slices.Reverse(chain)
	return chain
}

func deliveryDiff(state, parent, candidate string) (Object, string, bool, error) {
	empty := Object{"added": []string{}, "changed": []string{}, "removed": []string{}}
	if parent == "" {
		return empty, "", false, nil
	}
	oldDir := filepath.Join(state, "harness/versions", parent)
	newDir := filepath.Join(state, "harness/versions", candidate)
	for _, dir := range []string{oldDir, newDir} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return empty, "", false, nil
		}
	}
	result, err := versionDiff(oldDir, newDir)
	if err != nil {
		return nil, "", false, err
	}
	added, changed, removed, patches := []string{}, []string{}, []string{}, []string{}
	changes, _ := result["changes"].([]any)
	for _, raw := range changes {
		row, ok := raw.(Object)
		if !ok {
			continue
		}
		name, _ := row["file"].(string)
		if name == "" {
			continue
		}
		before, after := row["before"], row["after"]
		switch {
		case before == nil && after != nil:
			added = append(added, name)
		case before != nil && after == nil:
			removed = append(removed, name)
		case before != nil && after != nil:
			changed = append(changed, name)
		default:
			continue
		}
		if patch, ok := row["patch"].(string); ok && patch != "" {
			patches = append(patches, patch)
		}
	}
	patch := ""
	if len(patches) > 0 {
		patch = strings.Join(patches, "\n") + "\n"
	}
	diff := Object{"added": added, "changed": changed, "removed": removed}
	return diff, patch, len(added)+len(changed)+len(removed) > 0, nil
}

func deliveryBaselineHash(versions []deliveryVersion, facts *reportFacts) string {
	for _, item := range versions {
		if item.version == "v0" {
			if item.hash != "" {
				return item.hash
			}
		}
	}
	if facts != nil && facts.inputs != nil {
		if hash, _ := facts.inputs["harness"].(string); hash != "" {
			return hash
		}
	}
	return ""
}

func deliveryResearcher(records []deliveryRecord, inputs Object) any {
	saved := map[string]string{}
	order := []string{}
	selected, fallback := "", ""
	for _, r := range records {
		switch r.kind {
		case "researcher_saved":
			version, _ := r.data["version"].(string)
			hash, _ := r.data["hash"].(string)
			if version == "" {
				continue
			}
			if _, exists := saved[version]; !exists {
				order = append(order, version)
			}
			saved[version] = hash
		case "researcher_selected":
			if version, _ := r.data["version"].(string); version != "" {
				selected = version
			}
		case "delivery_fallback":
			if version, _ := r.data["version"].(string); version != "" {
				fallback = version
			}
		}
	}
	if inputs != nil {
		if assetsObj, ok := inputs["assets"].(Object); ok {
			if resObj, ok := assetsObj["researcher"].(Object); ok {
				ver, _ := resObj["version"].(string)
				h := strings.TrimPrefix(fmt.Sprint(resObj["hash"]), "sha256:")
				if ver != "" {
					if h == "" {
						h = saved[ver]
					}
					return Object{"version": ver, "hash": h}
				}
			}
		}
		if value, ok := inputs["researcher"]; ok {
			version, hash := "", ""
			switch v := value.(type) {
			case string:
				version = v
			case Object:
				version, _ = v["version"].(string)
				hash, _ = v["hash"].(string)
			}
			if version != "" {
				if hash == "" {
					hash = saved[version]
				}
				return Object{"version": version, "hash": hash}
			}
		}
	}
	pick := selected
	if pick == "" {
		pick = fallback
	}
	if pick == "" {
		if _, ok := saved["r0"]; ok {
			pick = "r0"
		} else if len(order) > 0 {
			pick = order[len(order)-1]
		}
	}
	if pick == "" {
		return nil
	}
	return Object{"version": pick, "hash": saved[pick]}
}

func deliveryAssetValue(value any, prefer ...string) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, v != ""
	case Object:
		for _, key := range prefer {
			if text, _ := v[key].(string); text != "" {
				return text, true
			}
		}
	}
	return "", false
}

func collectDeliveryAssets(value any, prefer []string, add func(string)) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			collectDeliveryAssets(item, prefer, add)
		}
	case []string:
		for _, item := range v {
			collectDeliveryAssets(item, prefer, add)
		}
	default:
		if text, ok := deliveryAssetValue(value, prefer...); ok {
			add(text)
		}
	}
}

func deliveryInputs(facts *reportFacts, records []deliveryRecord) Object {
	experience, skills := []string{}, []string{}
	seenExperience, seenSkills := map[string]bool{}, map[string]bool{}
	addExperience := func(value string) {
		if value != "" && !seenExperience[value] {
			seenExperience[value] = true
			experience = append(experience, value)
		}
	}
	addSkill := func(value string) {
		if value != "" && !seenSkills[value] {
			seenSkills[value] = true
			skills = append(skills, value)
		}
	}
	for _, r := range records {
		if r.kind != "experience_saved" {
			continue
		}
		if version, _ := r.data["version"].(string); version != "" {
			addExperience(version)
		}
	}
	var inputs Object
	if facts != nil {
		inputs = facts.inputs
	}
	if inputs != nil {
		if assetsObj, ok := inputs["assets"].(Object); ok {
			if value, ok := assetsObj["experience"]; ok {
				collectDeliveryAssets(value, []string{"version", "name", "hash"}, addExperience)
			}
			if value, ok := assetsObj["skills"]; ok {
				collectDeliveryAssets(value, []string{"name", "version", "hash"}, addSkill)
			}
		}
		if value, ok := inputs["experience"]; ok {
			collectDeliveryAssets(value, []string{"version", "name", "hash"}, addExperience)
		}
		if value, ok := inputs["skills"]; ok {
			collectDeliveryAssets(value, []string{"name", "version", "hash"}, addSkill)
		}
		if files, ok := inputs["material_files"].([]any); ok {
			for _, raw := range files {
				row, ok := raw.(Object)
				if !ok {
					continue
				}
				name, _ := row["name"].(string)
				switch name {
				case "experience":
					if value, ok := deliveryAssetValue(row, "version", "hash"); ok {
						addExperience(value)
					}
				case "skill", "skills":
					if value, ok := deliveryAssetValue(row, "name", "version", "hash"); ok {
						addSkill(value)
					}
				}
			}
		}
	}
	return Object{"experience": experience, "skills": skills}
}

func deliveryRegressionRows(pair Object) []any {
	out := []any{}
	if pair == nil {
		return out
	}
	tasks, _ := pair["tasks"].(Object)
	names := make([]string, 0, len(tasks))
	for name := range tasks {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		row, _ := tasks[name].(Object)
		left, _ := row["left"].(Object)
		right, _ := row["right"].(Object)
		base, okBase := practiceNumber(left["mean"])
		candidate, okCandidate := practiceNumber(right["mean"])
		if okBase && okCandidate && candidate < base {
			out = append(out, Object{"task": name, "baseline": base, "candidate": candidate})
		}
	}
	return out
}

type deliveryExamEvidence struct {
	result      Object
	blind       any
	control     bool
	sameModel   bool
	modelsKnown bool
}

func deliveryExamEvidenceFrom(report Object) (deliveryExamEvidence, bool) {
	var evidence deliveryExamEvidence
	exams, _ := report["exams"].([]any)
	if len(exams) == 0 {
		return evidence, false
	}
	for i := len(exams) - 1; i >= 0; i-- {
		exam, ok := exams[i].(Object)
		if !ok {
			continue
		}
		comparison, _ := exam["comparison"].(Object)
		rows, _ := comparison["rows"].([]any)
		var delivered, baseline Object
		for _, raw := range rows {
			row, ok := raw.(Object)
			if !ok {
				continue
			}
			switch row["object"] {
			case "delivered":
				delivered = row
			case "baseline":
				baseline = row
			}
		}
		if baseline == nil && comparison != nil {
			for _, raw := range rows {
				row, ok := raw.(Object)
				if ok && row["object"] == comparison["baseline"] {
					baseline = row
				}
			}
		}
		if delivered == nil || baseline == nil {
			continue
		}
		mean, okMean := practiceNumber(delivered["aggregate"])
		delta, okDelta := practiceNumber(delivered["delta"])
		if _, okBase := practiceNumber(baseline["aggregate"]); !okMean || !okDelta || !okBase {
			continue
		}
		result := Object{"mean": mean, "delta": delta}
		if results, ok := exam["results"].(Object); ok {
			if row, ok := results["delivered"].(Object); ok {
				if n, ok := deliveryInt(row["counted"]); ok {
					result["n"] = n
				}
			}
		}
		evidence.control = true
		if status, _ := exam["status"].(string); status != "finished" {
			evidence.control = false
			if status != "" {
				result["status"] = status
			}
		}
		if exam["changed_since_start"] == true {
			evidence.control = false
		}
		if delivered["delta_approx"] == true {
			evidence.control = false
		}
		if blind, ok := exam["blind"].(bool); ok {
			result["blind"] = blind
			evidence.blind = blind
			// A same-user test is explicitly labeled not blind; report its
			// numbers, but never treat it as control evidence.
			if !blind {
				evidence.control = false
			}
		}
		_, baseHasModel := baseline["model"]
		_, deliveredHasModel := delivered["model"]
		if baseHasModel && deliveredHasModel {
			evidence.modelsKnown = true
			evidence.sameModel = sameStudy(baseline["model"], delivered["model"])
		}
		evidence.result = result
		return evidence, true
	}
	return evidence, true
}

func deliveryEvaluationPair(pair any) Object {
	obj, ok := pair.(Object)
	if !ok {
		return nil
	}
	common, okCommon := deliveryInt(obj["common"])
	mean, okMean := practiceNumber(obj["right_mean"])
	if !okCommon || common <= 0 || !okMean {
		return nil
	}
	row := Object{"n": common, "mean": mean}
	if delta, ok := practiceNumber(obj["delta"]); ok {
		row["delta"] = delta
	}
	return row
}

func deliveryCost(report Object, facts *reportFacts, records []deliveryRecord) Object {
	seconds := float64(0)
	if facts != nil {
		seconds = facts.seconds
	}
	runs := 0
	for _, r := range records {
		if r.kind != "run_finished" || r.data["imported"] != nil {
			continue
		}
		area, _ := r.data["area"].(string)
		if area == "dev" || strings.HasPrefix(area, "dev/") || strings.HasPrefix(area, "exam/") {
			runs++
		}
	}
	tokens := int64(0)
	addTokens := func(row Object) {
		if row == nil {
			return
		}
		if total, ok := row["total"].(Object); ok {
			row = total
		}
		if n, ok := deliveryInt(row["total_tokens"]); ok && n > 0 {
			tokens += int64(n)
		}
	}
	if costs, ok := report["costs"].(Object); ok {
		for _, key := range []string{"development", "baseline", "delivery_trials", "access_checks"} {
			if row, ok := costs[key].(Object); ok {
				addTokens(row)
			}
		}
	}
	if exams, ok := report["exams"].([]any); ok {
		for _, raw := range exams {
			exam, ok := raw.(Object)
			if !ok {
				continue
			}
			costs, _ := exam["costs"].(Object)
			for _, rawCost := range costs {
				if row, ok := rawCost.(Object); ok {
					addTokens(row)
				}
			}
		}
	}
	return Object{"developer_seconds": seconds, "solver_runs": runs, "tokens": tokens}
}

// Verification separates passing the delivery check from verifying an
// improvement. improvement_verified requires a completed control comparison
// (a reserved split or a finished, not explicitly non-blind exam comparison),
// a changed candidate hash, and a strictly positive delta with no control
// regression. Practice comparisons are development evidence and never suffice.
// With no control evidence the status is delivery_checked; an attempted but
// unusable control comparison is inconclusive.
func deliveryVerification(exam deliveryExamEvidence, examAttempted bool, reserved Object, reservedAttempted bool, baselineHash, candidateHash string) Object {
	deltas := []float64{}
	conditions := []string{}
	if exam.result != nil && exam.control {
		if delta, ok := practiceNumber(exam.result["delta"]); ok {
			deltas = append(deltas, delta)
		}
		conditions = append(conditions, "exam comparison")
		if exam.blind == true {
			conditions = append(conditions, "blind exam")
		}
		if exam.modelsKnown && exam.sameModel {
			conditions = append(conditions, "same model")
		}
	}
	if reserved != nil {
		if delta, ok := practiceNumber(reserved["delta"]); ok {
			deltas = append(deltas, delta)
			conditions = append(conditions, "reserved split")
		}
	}
	if len(deltas) == 0 {
		if examAttempted || reservedAttempted {
			return Object{"status": "inconclusive", "conditions": []string{"control comparison incomplete"}}
		}
		return Object{"status": "delivery_checked", "conditions": []string{"delivery check passed"}}
	}
	if baselineHash != "" && baselineHash == candidateHash {
		return Object{"status": "inconclusive", "conditions": conditions}
	}
	improved := true
	for _, delta := range deltas {
		if !(delta > 0) {
			improved = false
			break
		}
	}
	status := "inconclusive"
	if improved {
		status = "improvement_verified"
	}
	return Object{"status": status, "conditions": conditions}
}

func deliveryEvaluation(report Object, facts *reportFacts, records []deliveryRecord, baselineHash string) Object {
	delivery, _ := report["delivery"].(Object)
	done, _ := delivery["delivered"].(Object)
	candidateVersion, _ := done["version"].(string)
	candidateHash, _ := done["hash"].(string)
	results := Object{}
	practicePair, _ := report["practice"].(Object)
	if practice := deliveryEvaluationPair(practicePair); practice != nil {
		results["practice"] = practice
	}
	reservedPair, _ := report["reserved"].(Object)
	var reserved Object
	reservedAttempted := reservedPair != nil
	if reserved = deliveryEvaluationPair(reservedPair); reserved != nil {
		results["reserved"] = reserved
	}
	exam, examAttempted := deliveryExamEvidenceFrom(report)
	if exam.result != nil {
		results["exam"] = exam.result
	}
	verification := deliveryVerification(exam, examAttempted, reserved, reservedAttempted, baselineHash, candidateHash)
	return Object{
		"schema_version": 1,
		"kind":           "evaluation",
		"baseline":       Object{"version": "v0", "hash": baselineHash},
		"candidate":      Object{"version": candidateVersion, "hash": candidateHash},
		"results":        results,
		"regressions":    deliveryMergedRegressions(reservedPair, practicePair),
		"cost":           deliveryCost(report, facts, records),
		"verification":   verification,
	}
}

func deliveryMergedRegressions(reservedPair, practicePair Object) []any {
	byTask := map[string]Object{}
	for _, row := range deliveryRegressionRows(practicePair) {
		if obj, ok := row.(Object); ok {
			if task, ok := obj["task"].(string); ok {
				byTask[task] = obj
			}
		}
	}
	for _, row := range deliveryRegressionRows(reservedPair) {
		if obj, ok := row.(Object); ok {
			if task, ok := obj["task"].(string); ok {
				byTask[task] = obj
			}
		}
	}
	tasks := make([]string, 0, len(byTask))
	for task := range byTask {
		tasks = append(tasks, task)
	}
	slices.Sort(tasks)
	out := make([]any, 0, len(tasks))
	for _, task := range tasks {
		out = append(out, byTask[task])
	}
	return out
}

func deliveryInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if v != float64(int64(v)) {
			return 0, false
		}
		return int(v), true
	case interface{ Int64() (int64, error) }:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

func deliveryAcceptRecord(done Object, records []deliveryRecord) int {
	if n, ok := deliveryInt(done["record"]); ok {
		return n
	}
	version, _ := done["version"].(string)
	hash, _ := done["hash"].(string)
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if r.kind == "delivery_checked" && r.data["outcome"] == "passed" && r.data["version"] == version && r.data["hash"] == hash {
			return r.seq
		}
	}
	return -1
}

func writeDeliveryFile(path string, raw []byte) error {
	if err := configfile.Create(path, raw); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("unexpected exported delivery file")
	}
	return nil
}

func writeDeliveryJSON(path string, data Object) error {
	raw, err := identity.Canonical(data)
	if err != nil {
		return err
	}
	return writeDeliveryFile(path, append(raw, '\n'))
}

func writeDeliveryPackage(state, dir string, report Object, facts *reportFacts, program Object) (Object, error) {
	delivery, _ := report["delivery"].(Object)
	done, _ := delivery["delivered"].(Object)
	usage, err := deliveryUsage(report, program)
	if err != nil {
		return nil, err
	}
	records, err := readDeliveryLedger(state)
	if err != nil {
		return nil, err
	}
	doneChecks := []string{}
	if done["folder_matches_hash"] == true {
		doneChecks = append(doneChecks, "folder_matches_hash")
	}
	if done["manifest_matches_hash"] == true {
		doneChecks = append(doneChecks, "manifest_matches_hash")
	}
	deliveryJSON := Object{
		"schema_version": 1,
		"kind":           "harness_delivery",
		"experiment":     report["experiment"],
		"version":        done["version"],
		"hash":           done["hash"],
		"entry":          deliveryEntry(report, program),
		"usage":          usage,
		"rollback":       "restore_original_arguments",
		"delivery_check": Object{"passed": len(doneChecks) == 2, "checks": doneChecks},
	}

	versions := deliveryVersions(state, records)
	baselineHash := deliveryBaselineHash(versions, facts)
	evaluationJSON := deliveryEvaluation(report, facts, records, baselineHash)

	candidateVersion, _ := done["version"].(string)
	parents := deliveryParents(versions, candidateVersion)
	parent := ""
	if len(parents) > 0 {
		parent = parents[len(parents)-1]
	}
	diff, patch, diffNonEmpty, err := deliveryDiff(state, parent, candidateVersion)
	if err != nil {
		return nil, err
	}
	provenanceJSON := Object{
		"schema_version": 1,
		"experiment":     report["experiment"],
		"version":        candidateVersion,
		"parents":        parents,
		"researcher":     deliveryResearcher(records, nil),
		"inputs":         deliveryInputs(facts, records),
		"diff":           diff,
		"harness_hash":   done["hash"],
	}
	if facts != nil && facts.inputs != nil {
		provenanceJSON["researcher"] = deliveryResearcher(records, facts.inputs)
	}
	if record := deliveryAcceptRecord(done, records); record >= 0 {
		provenanceJSON["record"] = record
	}

	written := []string{}
	defer func() {
		for _, path := range written {
			os.Remove(path)
		}
	}()
	write := func(name string, fn func(string) error) (string, error) {
		path := filepath.Join(dir, name)
		if err := fn(path); err != nil {
			return "", err
		}
		written = append(written, path)
		return path, nil
	}
	deliveryPath, err := write("delivery.json", func(p string) error { return writeDeliveryJSON(p, deliveryJSON) })
	if err != nil {
		return nil, err
	}
	evaluationPath, err := write("evaluation.json", func(p string) error { return writeDeliveryJSON(p, evaluationJSON) })
	if err != nil {
		return nil, err
	}
	provenancePath, err := write("provenance.json", func(p string) error { return writeDeliveryJSON(p, provenanceJSON) })
	if err != nil {
		return nil, err
	}
	paths := Object{"delivery": deliveryPath, "evaluation": evaluationPath, "provenance": provenancePath}
	if diffNonEmpty && patch != "" {
		changesPath, err := write("changes.patch", func(p string) error { return writeDeliveryFile(p, []byte(patch)) })
		if err != nil {
			return nil, err
		}
		paths["changes"] = changesPath
	}
	written = nil
	return paths, nil
}
