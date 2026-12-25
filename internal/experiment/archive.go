package experiment

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/skills"
)

// Archive exports a read-only Experiment Archive (docs/io-contract.md §3.1)
// from state into dest. It never modifies state, refuses non-empty or
// overlapping destinations, builds inside a sibling staging directory, and
// commits atomically on success.
//
// manifest.json lists every regular file written inside the archive except
// manifest.json itself.
func Archive(state, dest string, withArtifacts bool) (Object, error) {
	absState, err := resolveArchiveState(state)
	if err != nil {
		return nil, err
	}
	target, existed, err := experienceExportTarget(absState, dest)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(target)
	createdParents, err := experienceMakeParents(parent)
	if err != nil {
		return nil, err
	}
	cleanupParents := func() {
		for i := len(createdParents) - 1; i >= 0; i-- {
			_ = os.Remove(createdParents[i])
		}
	}
	stage, err := os.MkdirTemp(parent, ".archive-export-")
	if err != nil {
		cleanupParents()
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(stage)
			cleanupParents()
		}
	}()

	ctx, err := loadArchiveContext(absState)
	if err != nil {
		return nil, err
	}
	excluded := []Object{
		{"pattern": "exam/**", "reason": "private_exam"},
		{"pattern": "private-scoring/**", "reason": "private_exam"},
		{"pattern": "**/auth*|**/*token*|**/*secret*|**/*.env", "reason": "credentials_scrubbed"},
	}

	// 1. Ledger copy
	if err := archiveCopyRegularFile(filepath.Join(absState, "ledger/ledger.jsonl"), filepath.Join(stage, "ledger/events.jsonl")); err != nil {
		return nil, err
	}
	// 2. config.json, lock.json, plan.json
	if err := writeArchiveJSON(filepath.Join(stage, "config.json"), buildArchiveConfig(ctx)); err != nil {
		return nil, err
	}
	if err := writeArchiveJSON(filepath.Join(stage, "lock.json"), buildArchiveLock(ctx)); err != nil {
		return nil, err
	}
	if err := writeArchiveJSON(filepath.Join(stage, "plan.json"), buildArchivePlan(ctx)); err != nil {
		return nil, err
	}
	// 3. versions/
	if err := writeArchiveVersions(ctx, stage); err != nil {
		return nil, err
	}
	// 4. iterations/
	if err := writeArchiveIterations(ctx, stage); err != nil {
		return nil, err
	}
	// 5. runs/
	_, err = writeArchiveRuns(ctx, stage, withArtifacts)
	if err != nil {
		return nil, err
	}
	if !withArtifacts {
		excluded = append(excluded, Object{"pattern": "artifacts/external/**", "reason": "large_artifact"})
	}
	// 6. sessions/
	if err := writeArchiveSessions(ctx, stage); err != nil {
		return nil, err
	}
	// 7. evaluations/
	if err := writeArchiveEvaluations(ctx, stage); err != nil {
		return nil, err
	}
	// 8. experience/records.jsonl, skills/, and proposals/
	if err := writeArchiveExperience(ctx, stage); err != nil {
		return nil, err
	}
	if err := writeArchiveSkillsAndProposals(ctx, stage); err != nil {
		return nil, err
	}
	// 9. report.json and report.md
	if err := writeArchiveJSON(filepath.Join(stage, "report.json"), ctx.report); err != nil {
		return nil, err
	}
	if err := writeArchiveBytes(filepath.Join(stage, "report.md"), []byte(ctx.markdown)); err != nil {
		return nil, err
	}
	// 10. manifest.json (lists every file in the archive except manifest.json itself)
	files, err := buildArchiveManifestFiles(stage)
	if err != nil {
		return nil, err
	}
	manifest := Object{
		"schema_version": 1,
		"kind":           "experiment_archive",
		"experiment":     ctx.experimentID,
		"created":        time.Now().UTC().Format(time.RFC3339),
		"files":          files,
		"excluded":       excluded,
	}
	if err := writeArchiveJSON(filepath.Join(stage, "manifest.json"), manifest); err != nil {
		return nil, err
	}
	if err := commitArchiveStage(stage, target, existed); err != nil {
		return nil, err
	}
	committed = true
	return Object{
		"schema_version": 1,
		"stage":          "archive",
		"ready":          true,
		"issues":         []any{},
		"next_action":    "review_archive",
		"experiment":     ctx.experimentID,
		"export":         target,
		"files":          len(files),
		"excluded":       len(excluded),
	}, nil
}

func resolveArchiveState(state string) (string, error) {
	abs, err := filepath.Abs(state)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	info, err := os.Lstat(abs)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("No experiment history here")
	}
	ledgerDir := filepath.Join(abs, "ledger")
	realLedger, err := filepath.EvalSymlinks(ledgerDir)
	if err != nil || realLedger != ledgerDir {
		return "", errors.New("invalid experiment ledger location")
	}
	lf, err := os.Lstat(filepath.Join(ledgerDir, "ledger.jsonl"))
	if err != nil || !lf.Mode().IsRegular() {
		return "", errors.New("missing experiment ledger")
	}
	if stat, ok := lf.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
		return "", errors.New("invalid experiment ledger link")
	}
	return abs, nil
}

type archiveContext struct {
	state        string
	experimentID string
	records      []deliveryRecord
	facts        reportFacts
	result       Object
	report       Object
	markdown     string
	scenarioCfg  Object
	split        Object
	splitHash    string
	evalFrozen   Object
	planAccepted Object
	planSeq      int
	expStarted   Object
	versions     []deliveryVersion
}

func loadArchiveContext(state string) (*archiveContext, error) {
	records, err := readDeliveryLedger(state)
	if err != nil {
		return nil, err
	}
	report, markdown, facts, result, err := buildReportData(state)
	if err != nil {
		if err.Error() != "incomplete experiment" {
			return nil, err
		}
		if result == nil {
			result, err = readResults(state, false, &facts)
			if err != nil {
				return nil, err
			}
		}
	}
	ctx := &archiveContext{
		state:   state,
		records: records,
		facts:   facts,
		result:  result,
		planSeq: -1,
	}
	for _, r := range records {
		switch r.kind {
		case "experiment_started":
			if ctx.expStarted == nil {
				ctx.expStarted = r.data
			}
		case "split_locked":
			ctx.split = r.data
			if h, _ := r.data["hash"].(string); h != "" {
				ctx.splitHash = h
			}
		case "scenario":
			if cfg, ok := r.data["config"].(Object); ok && ctx.scenarioCfg == nil {
				ctx.scenarioCfg = cfg
			}
		case "evaluation_frozen":
			ctx.evalFrozen = r.data
		case "plan_accepted":
			ctx.planAccepted = r.data
			ctx.planSeq = r.seq
		}
	}
	if fileCfg := readArchiveJSONFile(filepath.Join(state, "frozen/scenario/scenario.json")); fileCfg != nil {
		ctx.scenarioCfg = fileCfg
	}
	if ctx.split == nil {
		ctx.split = readArchiveJSONFile(filepath.Join(state, "split.lock.json"))
	}
	if ctx.splitHash == "" {
		if raw, err := archiveReadRegular(filepath.Join(state, "split.lock.json")); err == nil {
			sum := sha256.Sum256(raw)
			ctx.splitHash = hex.EncodeToString(sum[:])
		}
	}
	ctx.experimentID = resolveArchiveExperimentID(state, ctx.expStarted, facts.scenario != nil)
	ctx.versions = deliveryVersions(state, records)
	if report == nil {
		report, markdown = archiveReportFallback(state, ctx.experimentID, result, &facts)
	}
	ctx.report = report
	ctx.markdown = markdown
	return ctx, nil
}

func resolveArchiveExperimentID(state string, expStarted Object, hasScenario bool) string {
	if expStarted != nil {
		if exp, ok := expStarted["experiment"].(Object); ok {
			if id, _ := exp["id"].(string); strings.TrimSpace(id) != "" && id != "scenario" {
				return strings.TrimSpace(id)
			}
		}
	}
	base := filepath.Base(state)
	parent := filepath.Base(filepath.Dir(state))
	if base == "state" && parent != "" && parent != "." && parent != string(filepath.Separator) {
		return parent
	}
	if parent == "rounds" && base != "" && base != "." && base != string(filepath.Separator) {
		return base
	}
	if expStarted != nil {
		if exp, ok := expStarted["experiment"].(Object); ok {
			if id, _ := exp["id"].(string); strings.TrimSpace(id) != "" {
				return strings.TrimSpace(id)
			}
		}
	}
	if hasScenario {
		return "scenario"
	}
	return experiencePathExperiment(state)
}

func buildArchiveConfig(ctx *archiveContext) Object {
	cfg := Object{"schema_version": 1, "experiment": ctx.experimentID}
	if ctx.scenarioCfg != nil {
		cleaned := scrubArchiveValue("", ctx.scenarioCfg)
		if m, ok := cleaned.(Object); ok {
			for k, v := range m {
				if k == "exam" {
					cfg["exam"] = scrubArchiveExamConfig(v)
					continue
				}
				cfg[k] = v
			}
		}
	}
	if ctx.split != nil {
		splitObj, _ := ctx.split["split"].(Object)
		if splitObj == nil {
			splitObj = ctx.split
		}
		practice, _ := splitObj["practice"].([]any)
		if practice == nil {
			practice = []any{}
		}
		examTasks, _ := splitObj["exam"].([]any)
		cfg["split"] = Object{
			"practice":        practice,
			"exam_task_count": len(examTasks),
		}
	}
	return cfg
}

func buildArchiveLock(ctx *archiveContext) Object {
	if diskLock := readArchiveJSONFile(filepath.Join(ctx.state, "lock.json")); diskLock != nil && diskLock["kind"] == "run_lock" {
		return scrubArchiveValue("", diskLock).(Object)
	}
	inputs := Object{}
	if ctx.facts.scenario != nil {
		if h := archivePrefixHash(archiveString(ctx.facts.scenario, "hash")); h != "" {
			inputs["scenario"] = Object{"hash": h}
		}
	}
	if h := archivePrefixHash(ctx.splitHash); h != "" {
		inputs["split"] = Object{"hash": h}
	}
	if ctx.evalFrozen != nil {
		evalID := archiveString(ctx.evalFrozen, "evaluation_id")
		if evalID == "" {
			evalID = archiveString(ctx.evalFrozen, "snapshot_hash")
		}
		if evalID != "" {
			inputs["evaluation"] = Object{"id": archivePrefixHash(evalID)}
		}
	}
	if h := deliveryBaselineHash(ctx.versions, &ctx.facts); h != "" {
		inputs["harness"] = Object{"version": "v0", "hash": archivePrefixHash(h)}
	}
	var planInputs Object
	if ctx.planAccepted != nil {
		planInputs, _ = ctx.planAccepted["inputs"].(Object)
	}
	if res := deliveryResearcher(ctx.records, planInputs); res != nil {
		if obj, ok := res.(Object); ok {
			entry := Object{"version": obj["version"]}
			if h := archivePrefixHash(archiveString(obj, "hash")); h != "" {
				entry["hash"] = h
			}
			inputs["researcher"] = entry
		}
	}
	models := Object{}
	if s := archiveNestedString(ctx.scenarioCfg, "models", "solver"); s != "" {
		models["solver"] = s
	} else if s := archiveString(ctx.facts.scenario, "solver_model"); s != "" {
		models["solver"] = s
	}
	if d := archiveNestedString(ctx.scenarioCfg, "models", "developer"); d != "" {
		models["developer"] = d
	} else if d := archiveString(ctx.facts.scenario, "developer_model"); d != "" {
		models["developer"] = d
	}
	if len(models) > 0 {
		inputs["models"] = models
	}
	limits := buildArchiveLimits(ctx)
	if len(limits) > 0 {
		inputs["limits"] = limits
	}
	assets := Object{"experience": []any{}, "skills": []any{}}
	if planInputs != nil {
		if rawAssets, ok := planInputs["assets"].(Object); ok {
			if res, ok := rawAssets["researcher"].(Object); ok && inputs["researcher"] == nil {
				inputs["researcher"] = scrubArchiveValue("", res)
			}
			if exp, ok := rawAssets["experience"].([]any); ok {
				assets["experience"] = scrubArchiveValue("", exp)
			}
			if skList, ok := rawAssets["skills"].([]any); ok {
				assets["skills"] = scrubArchiveValue("", skList)
			}
			if mp, ok := rawAssets["memory_pack"].(Object); ok {
				assets["memory_pack"] = scrubArchiveValue("", mp)
			}
		} else {
			if exp, ok := planInputs["experience"].([]any); ok && len(exp) > 0 {
				assets["experience"] = scrubArchiveValue("", exp)
			}
			if skList, ok := planInputs["skills"].([]any); ok && len(skList) > 0 {
				assets["skills"] = scrubArchiveValue("", skList)
			}
		}
	}
	inputs["assets"] = assets

	lock := Object{
		"schema_version": 1,
		"kind":           "run_lock",
		"experiment":     ctx.experimentID,
		"inputs":         inputs,
	}
	if ctx.facts.planID != "" {
		lock["plan_id"] = archivePrefixHash(ctx.facts.planID)
	}
	return lock
}

func buildArchiveLimits(ctx *archiveContext) Object {
	out := Object{}
	readFrom := func(src Object) {
		if src == nil {
			return
		}
		for _, k := range []string{"dev_seconds", "run_seconds", "parallel_runs", "parallel"} {
			if v, ok := src[k]; ok && v != nil {
				key := k
				if k == "parallel" {
					key = "parallel_runs"
				}
				if _, exists := out[key]; !exists {
					out[key] = v
				}
			}
		}
		if db, ok := src["dev_budget"].(Object); ok {
			if req, ok := db["requests"]; ok && req != nil {
				if _, exists := out["requests"]; !exists {
					out["requests"] = req
				}
			}
		}
	}
	if ctx.planAccepted != nil {
		if pi, ok := ctx.planAccepted["inputs"].(Object); ok {
			if l, ok := pi["limits"].(Object); ok {
				readFrom(l)
			}
		}
	}
	if ctx.scenarioCfg != nil {
		if l, ok := ctx.scenarioCfg["limits"].(Object); ok {
			readFrom(l)
		}
	}
	return out
}

func buildArchivePlan(ctx *archiveContext) Object {
	if ctx.planAccepted == nil && ctx.expStarted == nil {
		return Object{"schema_version": 1, "experiment": ctx.experimentID, "status": "unrecorded"}
	}
	plan := Object{"schema_version": 1, "experiment": ctx.experimentID}
	if ctx.planSeq >= 0 {
		plan["record"] = ctx.planSeq
	}
	if ctx.facts.planID != "" {
		plan["plan_id"] = archivePrefixHash(ctx.facts.planID)
	}
	if ctx.planAccepted != nil {
		if target, _ := ctx.planAccepted["target"].(string); target != "" {
			plan["target"] = target
		}
		if bc, ok := ctx.planAccepted["budget_change"]; ok && bc != nil {
			plan["budget_change"] = bc
		}
	}
	if ctx.evalFrozen != nil {
		if evalID := archiveString(ctx.evalFrozen, "evaluation_id"); evalID != "" {
			plan["evaluation_id"] = archivePrefixHash(evalID)
		}
		if methodID := archiveString(ctx.evalFrozen, "method_id"); methodID != "" {
			plan["method_id"] = methodID
		}
	}
	if ctx.expStarted != nil {
		if dl, ok := deliveryInt(ctx.expStarted["deadline"]); ok && dl > 0 {
			plan["deadline"] = time.Unix(int64(dl), 0).UTC().Format(time.RFC3339)
		}
	}
	if limits := buildArchiveLimits(ctx); len(limits) > 0 {
		plan["limits"] = limits
	}
	return plan
}

func archiveVersionStats(ctx *archiveContext) (map[string]Object, map[string]Object) {
	// Per-version practice mean/n and per-version cost.
	type scoreAcc struct {
		sum   float64
		count int
		tasks map[string][]float64
	}
	acc := map[string]*scoreAcc{}
	costs := map[string]struct {
		seconds float64
		runs    int
	}{}
	for _, r := range ctx.records {
		if r.kind != "run_finished" {
			continue
		}
		area, _ := r.data["area"].(string)
		if area != "dev" {
			continue
		}
		version, _ := r.data["version"].(string)
		if !versionName.MatchString(version) {
			continue
		}
		c := costs[version]
		c.runs++
		if rr, ok := r.data["run_result"].(Object); ok {
			if sec, ok := practiceNumber(rr["seconds"]); ok {
				c.seconds += sec
			}
		}
		costs[version] = c

		obs := practiceObservation(r.data)
		if practiceExclusion(obs, "finished") != "" || obs.Score == nil {
			continue
		}
		sa := acc[version]
		if sa == nil {
			sa = &scoreAcc{tasks: map[string][]float64{}}
			acc[version] = sa
		}
		sa.sum += *obs.Score
		sa.count++
		if obs.Task != "" {
			sa.tasks[obs.Task] = append(sa.tasks[obs.Task], *obs.Score)
		}
	}
	scoreMap := map[string]Object{}
	for v, sa := range acc {
		if sa.count == 0 {
			continue
		}
		taskMeans := Object{}
		for task, vals := range sa.tasks {
			sum := 0.0
			for _, x := range vals {
				sum += x
			}
			taskMeans[task] = rnd(sum/float64(len(vals)), 6)
		}
		scoreMap[v] = Object{
			"n":     sa.count,
			"mean":  rnd(sa.sum/float64(sa.count), 6),
			"tasks": taskMeans,
		}
	}
	costMap := map[string]Object{}
	for v, c := range costs {
		costMap[v] = Object{
			"seconds":     rnd(c.seconds, 3),
			"solver_runs": c.runs,
		}
	}
	return scoreMap, costMap
}

func archiveDeliveredVersion(ctx *archiveContext) string {
	if ctx.result == nil {
		return ""
	}
	delivery, _ := ctx.result["delivery"].(Object)
	done, _ := delivery["delivered"].(Object)
	v, _ := done["version"].(string)
	return v
}

func archiveFailedCheckVersions(ctx *archiveContext) map[string]bool {
	failed := map[string]bool{}
	for _, r := range ctx.records {
		if r.kind != "delivery_checked" {
			continue
		}
		v, _ := r.data["version"].(string)
		if v != "" && r.data["outcome"] != "passed" {
			failed[v] = true
		}
	}
	return failed
}

func writeArchiveVersions(ctx *archiveContext, stage string) error {
	versionsDir := filepath.Join(stage, "versions")
	if err := os.MkdirAll(versionsDir, 0o700); err != nil {
		return err
	}
	delivered := archiveDeliveredVersion(ctx)
	failedChecks := archiveFailedCheckVersions(ctx)
	activeCandidate := ""
	if ctx.result != nil {
		activeCandidate, _ = ctx.result["candidate"].(string)
	}
	practiceScores, _ := archiveVersionStats(ctx)
	reservedPair := deliveryEvaluationPair(nil)
	if ctx.result != nil {
		reservedPair = deliveryEvaluationPair(ctx.result["reserved"])
	}
	highestNum := -1
	hasV0 := false
	for _, v := range ctx.versions {
		if v.version == "v0" {
			hasV0 = true
		}
		if n := deliveryVersionNumber(v.version); n > highestNum {
			highestNum = n
		}
	}
	candidates := make([]Object, 0, len(ctx.versions))
	for i, v := range ctx.versions {
		srcDir := filepath.Join(ctx.state, "harness/versions", v.version)
		if info, err := os.Lstat(srcDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			if err := archiveCopySafeTree(srcDir, filepath.Join(versionsDir, v.version)); err != nil {
				return err
			}
		}
		srcMeta := srcDir + ".json"
		if err := archiveCopyRegularFileIfExists(srcMeta, filepath.Join(versionsDir, v.version+".json")); err != nil {
			return err
		}
		var parent any
		if v.version != "v0" {
			if versionName.MatchString(v.parent) && v.parent != v.version {
				parent = v.parent
			} else if i > 0 {
				parent = ctx.versions[i-1].version
			}
		}
		status := "rejected"
		reason := ""
		switch {
		case v.version == "v0":
			status = "reference"
		case delivered != "" && v.version == delivered:
			status = "accepted"
		case failedChecks[v.version]:
			status = "rejected"
			reason = "delivery check failed"
		case delivered == "" && activeCandidate == v.version:
			status = "candidate"
		case deliveryVersionNumber(v.version) < highestNum:
			status = "rejected"
			reason = "superseded by newer candidate"
		default:
			status = "rejected"
			reason = "not nominated for delivery"
		}
		row := Object{
			"version": v.version,
			"hash":    archivePrefixHash(v.hash),
			"parent":  parent,
			"status":  status,
		}
		if reason != "" {
			row["reason"] = reason
		}
		scores := Object{}
		if ps, ok := practiceScores[v.version]; ok {
			scores["practice"] = Object{"mean": ps["mean"], "n": ps["n"]}
		}
		if reservedPair != nil && (v.version == delivered || (delivered == "" && v.version == activeCandidate)) {
			scores["reserved"] = Object{"mean": reservedPair["mean"], "n": reservedPair["n"]}
		}
		if len(scores) > 0 {
			row["scores"] = scores
		}
		candidates = append(candidates, row)
	}
	var reference any
	if hasV0 {
		reference = "v0"
	}
	index := Object{
		"schema_version": 1,
		"reference":      reference,
		"candidates":     candidates,
	}
	return writeArchiveJSON(filepath.Join(versionsDir, "index.json"), index)
}

func writeArchiveIterations(ctx *archiveContext, stage string) error {
	practiceScores, versionCosts := archiveVersionStats(ctx)
	delivered := archiveDeliveredVersion(ctx)
	failedChecks := archiveFailedCheckVersions(ctx)
	versionParents := map[string]string{}
	for i, v := range ctx.versions {
		if v.version == "v0" {
			continue
		}
		if versionName.MatchString(v.parent) && v.parent != v.version {
			versionParents[v.version] = v.parent
		} else if i > 0 {
			versionParents[v.version] = ctx.versions[i-1].version
		}
	}
	type iterItem struct {
		seq       int
		accepted  bool
		parent    any
		candidate any
		reason    string
		session   string
		cost      Object
		score     Object
		notes     string
	}
	items := []iterItem{}
	seenVersion := map[string]bool{}
	lastVersion := ""
	inSession := false
	sessionSavedCandidate := false
	sessionRuns := 0
	for _, r := range ctx.records {
		switch r.kind {
		case "dev_session_started":
			inSession = true
			sessionSavedCandidate = false
			sessionRuns = 0
		case "run_finished":
			if r.data["area"] == "dev" && inSession {
				sessionRuns++
			}
		case "harness_saved":
			v, _ := r.data["version"].(string)
			if !versionName.MatchString(v) {
				continue
			}
			if v == "v0" {
				if lastVersion == "" {
					lastVersion = "v0"
				}
				continue
			}
			if seenVersion[v] {
				continue
			}
			seenVersion[v] = true
			if inSession {
				sessionSavedCandidate = true
			}
			accepted := delivered != "" && v == delivered
			note, _ := r.data["note"].(string)
			if note == "" {
				if meta := readArchiveJSONFile(filepath.Join(ctx.state, "harness/versions", v+".json")); meta != nil {
					note, _ = meta["note"].(string)
				}
			}
			reason := "saved candidate"
			switch {
			case accepted:
				reason = "accepted delivery"
			case failedChecks[v]:
				reason = "delivery check failed"
			case strings.TrimSpace(note) != "":
				reason = strings.TrimSpace(note)
			}
			var parent any
			if p := versionParents[v]; p != "" {
				parent = p
			} else if lastVersion != "" {
				parent = lastVersion
			}
			cost := Object{"seconds": float64(0), "solver_runs": 0}
			if vc, ok := versionCosts[v]; ok {
				cost = vc
			}
			var score Object
			if ps, ok := practiceScores[v]; ok {
				score = Object{"schema_version": 1, "version": v, "practice": ps}
			}
			items = append(items, iterItem{
				seq:       r.seq,
				accepted:  accepted,
				parent:    parent,
				candidate: v,
				reason:    reason,
				cost:      cost,
				score:     score,
				notes:     strings.TrimSpace(note),
			})
			lastVersion = v
		case "dev_session_finished":
			if !sessionSavedCandidate {
				sid, _ := r.data["session"].(string)
				reason := "session ended without saving a candidate"
				if ar, ok := r.data["agent_result"].(Object); ok {
					if ar["timed_out"] == true {
						reason = "session timed out without candidate"
					}
				}
				sec := float64(0)
				if s, ok := practiceNumber(r.data["seconds"]); ok {
					sec = rnd(s, 3)
				}
				var parent any
				if lastVersion != "" {
					parent = lastVersion
				}
				items = append(items, iterItem{
					seq:       r.seq,
					accepted:  false,
					parent:    parent,
					candidate: nil,
					reason:    reason,
					session:   sid,
					cost:      Object{"seconds": sec, "solver_runs": sessionRuns},
				})
			}
			inSession = false
			sessionSavedCandidate = false
			sessionRuns = 0
		}
	}
	if len(items) == 0 {
		return os.MkdirAll(filepath.Join(stage, "iterations"), 0o700)
	}
	for i, it := range items {
		id := fmt.Sprintf("%d", i+1)
		dir := filepath.Join(stage, "iterations", id)
		meta := Object{
			"iteration_id": id,
			"ledger_seq":   it.seq,
			"accepted":     it.accepted,
			"parent":       it.parent,
			"candidate":    it.candidate,
			"reason":       it.reason,
			"cost":         it.cost,
		}
		if it.session != "" {
			meta["session"] = it.session
		}
		if err := writeArchiveJSON(filepath.Join(dir, "meta.json"), meta); err != nil {
			return err
		}
		if it.score != nil {
			if err := writeArchiveJSON(filepath.Join(dir, "score.json"), it.score); err != nil {
				return err
			}
		}
		if it.notes != "" {
			if err := writeArchiveBytes(filepath.Join(dir, "notes.md"), []byte(it.notes+"\n")); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeArchiveEvaluations(ctx *archiveContext, stage string) error {
	dir := filepath.Join(stage, "evaluations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if ctx.result == nil {
		return nil
	}
	if ctx.result["practice"] != nil || ctx.result["baseline"] != nil {
		practiceDoc := Object{
			"schema_version": 1,
			"kind":           "practice_evaluation",
			"baseline":       ctx.result["baseline"],
			"candidate":      ctx.result["candidate"],
			"comparison":     ctx.result["practice"],
		}
		if err := writeArchiveJSON(filepath.Join(dir, "practice.json"), practiceDoc); err != nil {
			return err
		}
	}
	if ctx.result["reserved"] != nil {
		reservedDoc := Object{
			"schema_version": 1,
			"kind":           "reserved_evaluation",
			"candidate":      ctx.result["candidate"],
			"comparison":     ctx.result["reserved"],
		}
		if err := writeArchiveJSON(filepath.Join(dir, "reserved.json"), reservedDoc); err != nil {
			return err
		}
	}
	if exams, _ := ctx.result["exams"].([]any); len(exams) > 0 {
		summaries := make([]Object, 0, len(exams))
		for _, raw := range exams {
			ex, ok := raw.(Object)
			if !ok {
				continue
			}
			summary := Object{
				"exam":           ex["exam"],
				"record":         ex["record"],
				"results_record": ex["results_record"],
				"status":         ex["status"],
				"solver_model":   ex["solver_model"],
			}
			if b, ok := ex["blind"]; ok {
				summary["blind"] = b
			}
			if n, ok := ex["notice"]; ok {
				summary["notice"] = n
			}
			if comp, ok := ex["comparison"].(Object); ok {
				rows := []Object{}
				if rawRows, ok := comp["rows"].([]any); ok {
					for _, rr := range rawRows {
						row, ok := rr.(Object)
						if !ok {
							continue
						}
						// Keep aggregate metrics only; strip per-task holdout breakdown.
						rows = append(rows, Object{
							"object":        row["object"],
							"version":       row["version"],
							"model":         row["model"],
							"aggregate":     row["aggregate"],
							"delta":         row["delta"],
							"delta_approx":  row["delta_approx"],
							"delta_text":    row["delta_text"],
							"requests":      row["requests"],
							"total_tokens":  row["total_tokens"],
							"finished_runs": row["finished_runs"],
						})
					}
				}
				summary["comparison"] = Object{"baseline": comp["baseline"], "rows": rows}
			}
			summaries = append(summaries, summary)
		}
		examDoc := Object{
			"schema_version": 1,
			"kind":           "exam_evaluation",
			"exams":          summaries,
		}
		if err := writeArchiveJSON(filepath.Join(dir, "exam.json"), examDoc); err != nil {
			return err
		}
	}
	return nil
}

func writeArchiveExperience(ctx *archiveContext, stage string) error {
	records, err := ExperienceRecords(ctx.state)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, rec := range records {
		raw, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	return writeArchiveBytes(filepath.Join(stage, "experience/records.jsonl"), buf.Bytes())
}

func writeArchiveSkillsAndProposals(ctx *archiveContext, stage string) error {
	skillsStore := filepath.Join(ctx.state, "skills")
	if info, err := os.Lstat(skillsStore); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		entries, err := skills.List(skillsStore)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name, _ := e["name"].(string)
			ver, _ := deliveryInt(e["version"])
			if name == "" || ver <= 0 {
				continue
			}
			srcDir := filepath.Join(skillsStore, "versions", name, fmt.Sprintf("v%d", ver))
			if err := archiveCopySafeTree(srcDir, filepath.Join(stage, "skills", name)); err != nil {
				return err
			}
			if err := writeArchiveJSON(filepath.Join(stage, "assets/skills", name+".json"), e); err != nil {
				return err
			}
		}
	}
	negativeResults := []Object{}
	refusedItems := []Object{}
	for _, r := range ctx.records {
		switch r.kind {
		case "negative_result_recorded":
			negativeResults = append(negativeResults, scrubArchiveValue("", r.data).(Object))
		case "proposal_refused":
			refusedItems = append(refusedItems, scrubArchiveValue("", r.data).(Object))
		}
	}
	if len(negativeResults) > 0 || len(refusedItems) > 0 {
		doc := Object{
			"schema_version":   1,
			"negative_results": negativeResults,
			"refused":          refusedItems,
		}
		if err := writeArchiveJSON(filepath.Join(stage, "proposals/summary.json"), doc); err != nil {
			return err
		}
	}
	return nil
}

func buildArchiveManifestFiles(stage string) ([]Object, error) {
	files := []Object{}
	err := filepath.WalkDir(stage, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == stage || d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("unexpected symlink in archive stage")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("unexpected special file in archive stage")
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == "manifest.json" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		files = append(files, Object{
			"path":   relSlash,
			"sha256": "sha256:" + hex.EncodeToString(sum[:]),
			"bytes":  int64(len(raw)),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i]["path"].(string) < files[j]["path"].(string)
	})
	return files, nil
}

func commitArchiveStage(stage, target string, existed bool) error {
	if !existed {
		return os.Rename(stage, target)
	}
	entries, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	moved := []string{}
	for _, e := range entries {
		name := e.Name()
		if err := os.Rename(filepath.Join(stage, name), filepath.Join(target, name)); err != nil {
			for _, done := range moved {
				_ = os.RemoveAll(filepath.Join(target, done))
			}
			return err
		}
		moved = append(moved, name)
	}
	_ = os.Remove(stage)
	return nil
}

var (
	archiveSafeIDPattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	archiveHex64Pattern    = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	archiveBearerPattern   = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+/=]{8,}`)
	archiveSKPattern       = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{12,}`)
	archiveKeyAssignRegexp = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|auth[_-]?token|password|secret)\s*([:=])\s*["']?[^\s"',;]{6,}["']?`)
)

func archiveSafeID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.Contains(id, "..") && archiveSafeIDPattern.MatchString(id)
}

func archivePrefixHash(h string) string {
	h = strings.TrimSpace(h)
	if h == "" {
		return ""
	}
	if strings.HasPrefix(h, "sha256:") {
		return h
	}
	if archiveHex64Pattern.MatchString(h) {
		return "sha256:" + strings.ToLower(h)
	}
	return h
}

func archiveExcludedName(base string) bool {
	lower := strings.ToLower(base)
	if lower == ".env" || strings.HasPrefix(lower, ".env.") || strings.HasSuffix(lower, ".env") {
		return true
	}
	trimmed := strings.TrimLeft(lower, ".")
	if strings.HasPrefix(trimmed, "auth") || strings.HasPrefix(trimmed, "credentials") || strings.HasPrefix(trimmed, "oauth") {
		return true
	}
	for _, needle := range []string{"credential", "token", "secret", "password", "passwd", "apikey", "api_key", "api-key", "private_key", "private-key", "oauth", "authorization"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func archiveSensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	if strings.HasSuffix(lower, "_env") || strings.HasSuffix(lower, "_url_env") || strings.HasSuffix(lower, "_key_env") {
		return false
	}
	for _, needle := range []string{"secret", "token", "password", "passwd", "apikey", "api_key", "api-key", "private_key", "private-key", "credential", "authorization"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func scrubArchiveString(s string) string {
	s = archiveBearerPattern.ReplaceAllString(s, "Bearer [REDACTED]")
	s = archiveSKPattern.ReplaceAllString(s, "[REDACTED]")
	s = archiveKeyAssignRegexp.ReplaceAllString(s, "$1$2[REDACTED]")
	return s
}

func scrubArchiveValue(key string, v any) any {
	if key != "" && archiveSensitiveKey(key) {
		return "[REDACTED]"
	}
	switch x := v.(type) {
	case Object:
		out := Object{}
		for k, val := range x {
			out[k] = scrubArchiveValue(k, val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = scrubArchiveValue("", item)
		}
		return out
	case string:
		return scrubArchiveString(x)
	default:
		return v
	}
}

func scrubArchiveExamConfig(v any) any {
	obj, ok := v.(Object)
	if !ok {
		return scrubArchiveValue("exam", v)
	}
	out := Object{}
	for k, val := range obj {
		lower := strings.ToLower(k)
		if lower == "url" || lower == "grant" || lower == "key" || lower == "token" || archiveSensitiveKey(k) {
			continue
		}
		out[k] = scrubArchiveValue(k, val)
	}
	return out
}

func cloneArchiveObject(src Object) Object {
	if src == nil {
		return nil
	}
	out := make(Object, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
