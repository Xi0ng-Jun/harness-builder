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
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/ledger"
	"harness-builder/internal/skills"
)

// ArchiveOptions configures Experiment Archive export. By default
// (AuthorizedPrivate == false), Archive produces a public-safe archive that
// strictly whitelists public practice artifacts and excludes private grading
// materials, hidden tests, reserved task paths/raw IDs, and model credentials.
// Setting AuthorizedPrivate == true retains frozen submissions and ledger state
// so authorized private archives remain rescorable offline via Rescore.
type ArchiveOptions struct {
	WithArtifacts     bool
	AuthorizedPrivate bool
}

// Archive exports a read-only public Experiment Archive (docs/io-contract.md §3.1)
// from state into dest. It never modifies state, refuses non-empty or
// overlapping destinations, builds inside a sibling staging directory, and
// commits atomically on success.
//
// manifest.json lists every regular file written inside the archive except
// manifest.json itself.
func Archive(state, dest string, withArtifacts bool) (Object, error) {
	return ArchiveWithOptions(state, dest, ArchiveOptions{WithArtifacts: withArtifacts})
}

// ArchiveWithOptions exports a read-only Experiment Archive with explicit
// public vs authorized-private projection controls.
func ArchiveWithOptions(state, dest string, opts ArchiveOptions) (Object, error) {
	withArtifacts := opts.WithArtifacts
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

	ctx, err := loadArchiveContextWithOptions(absState, opts)
	if err != nil {
		return nil, err
	}
	excluded := []Object{
		{"pattern": "exam/**", "reason": "private_exam"},
		{"pattern": "private-scoring/**", "reason": "private_exam"},
		{"pattern": "**/auth*|**/*token*|**/*secret*|**/*.env", "reason": "credentials_scrubbed"},
	}
	if ctx.isBenchmark && !opts.AuthorizedPrivate {
		excluded = append(excluded,
			Object{"pattern": "frozen/pack/data/private/**", "reason": "private_grading_materials"},
			Object{"pattern": "runs/**/score/output/**", "reason": "private_grading_output"},
			Object{"pattern": "runs/**/verifier/score.*", "reason": "private_grading_output"},
		)
	}

	// 1. config.json, lock.json, plan.json
	if err := writeArchiveJSON(filepath.Join(stage, "config.json"), buildArchiveConfig(ctx)); err != nil {
		return nil, err
	}
	if err := writeArchiveJSON(filepath.Join(stage, "lock.json"), buildArchiveLock(ctx)); err != nil {
		return nil, err
	}
	if err := writeArchiveJSON(filepath.Join(stage, "plan.json"), buildArchivePlan(ctx)); err != nil {
		return nil, err
	}
	// 2. versions/
	if err := writeArchiveVersions(ctx, stage); err != nil {
		return nil, err
	}
	// 3. iterations/
	if err := writeArchiveIterations(ctx, stage); err != nil {
		return nil, err
	}
	// 4. runs/ (runs before writeArchiveLedger so ctx.hasPrivateExamRuns is known)
	_, err = writeArchiveRuns(ctx, stage, withArtifacts)
	if err != nil {
		return nil, err
	}
	if !withArtifacts {
		excluded = append(excluded, Object{"pattern": "artifacts/external/**", "reason": "large_artifact"})
	}
	// 5. Ledger copy (sanitized for public benchmark archives; full chain + domain markers retained for authorized private archives).
	if err := writeArchiveLedger(ctx, absState, stage); err != nil {
		return nil, err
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
	repObj, repMD := ctx.report, ctx.markdown
	if !opts.AuthorizedPrivate {
		repObj = scrubPublicBenchmarkReport(ctx, repObj)
		if ctx.isBenchmark {
			repMD = ctx.scrubPublicText(repMD)
		} else {
			repMD = scrubArchiveString(repMD)
		}
	}
	if err := writeArchiveJSON(filepath.Join(stage, "report.json"), repObj); err != nil {
		return nil, err
	}
	if err := writeArchiveBytes(filepath.Join(stage, "report.md"), []byte(repMD)); err != nil {
		return nil, err
	}
	if opts.AuthorizedPrivate && ctx.isBenchmark && len(ctx.rescoreEntries) > 0 {
		rescoreManifest := Object{
			"schema":      1,
			"dataset_id":  ctx.datasetID,
			"submissions": ctx.rescoreEntries,
		}
		if err := writeArchiveJSON(filepath.Join(stage, "rescore/manifest.json"), rescoreManifest); err != nil {
			return nil, err
		}
	}
	if opts.AuthorizedPrivate && ctx.isBenchmark && len(ctx.allRescoreEntries) > len(ctx.rescoreEntries) {
		fullRescoreManifest := Object{
			"schema":      1,
			"dataset_id":  ctx.datasetID,
			"submissions": ctx.allRescoreEntries,
		}
		if err := writeArchiveJSON(filepath.Join(stage, "rescore/full-manifest.json"), fullRescoreManifest); err != nil {
			return nil, err
		}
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
	if ctx.isBenchmark {
		scope := "public"
		if opts.AuthorizedPrivate {
			scope = "authorized_private"
		}
		manifest["archive_scope"] = scope
	}
	if err := writeArchiveJSON(filepath.Join(stage, "manifest.json"), manifest); err != nil {
		return nil, err
	}
	if err := commitArchiveStage(stage, target, existed); err != nil {
		return nil, err
	}
	if opts.AuthorizedPrivate {
		_ = os.Chmod(target, 0o700)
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
	state              string
	opts               ArchiveOptions
	experimentID       string
	records            []deliveryRecord
	facts              reportFacts
	result             Object
	report             Object
	markdown           string
	scenarioCfg        Object
	split              Object
	splitHash          string
	evalFrozen         Object
	planAccepted       Object
	planSeq            int
	expStarted         Object
	versions           []deliveryVersion
	isBenchmark        bool
	isCompare          bool
	compareSpec        Object
	compareReg         Object
	compareFin         Object
	datasetID          string
	reservedTasks      map[string]bool
	practiceTasks      map[string]bool
	blockTasks         map[string]string
	secretStrings      []string
	pairedSlots        []Object
	blocksSettled      []Object
	rescoreEntries     []Object
	allRescoreEntries  []Object
	hasPrivateExamRuns bool
}

func loadArchiveContext(state string) (*archiveContext, error) {
	return loadArchiveContextWithOptions(state, ArchiveOptions{})
}

func loadArchiveContextWithOptions(state string, opts ArchiveOptions) (*archiveContext, error) {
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
		state:         state,
		opts:          opts,
		records:       records,
		facts:         facts,
		result:        result,
		planSeq:       -1,
		isBenchmark:   facts.isBenchmark,
		isCompare:     facts.isCompare,
		reservedTasks: map[string]bool{},
		practiceTasks: map[string]bool{},
		blockTasks:    map[string]string{},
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
				if cfg["mode"] == benchmark.ProjectMode {
					ctx.isBenchmark = true
				}
			}
		case "evaluation_frozen":
			ctx.evalFrozen = r.data
		case "plan_accepted":
			ctx.planAccepted = r.data
			ctx.planSeq = r.seq
			if in, ok := r.data["inputs"].(Object); ok && in["mode"] == benchmark.ProjectMode {
				ctx.isBenchmark = true
			}
		case "compare_registered":
			ctx.isBenchmark, ctx.isCompare = true, true
			ctx.compareReg = r.data
		case "compare_finished":
			ctx.isBenchmark, ctx.isCompare = true, true
			ctx.compareFin = r.data
		case "block_reserved":
			ctx.isBenchmark = true
			if bid, tid := archiveString(r.data, "block_id"), archiveString(r.data, "task"); bid != "" && tid != "" {
				ctx.blockTasks[bid] = tid
			}
		case "compare_run":
			ctx.isBenchmark = true
			if bid, tid := archiveString(r.data, "block_id"), archiveString(r.data, "task"); bid != "" && tid != "" {
				ctx.blockTasks[bid] = tid
			}
			ctx.pairedSlots = append(ctx.pairedSlots, cloneArchiveObject(r.data))
		case "exam_started", "exam_run":
			if tid := archiveString(r.data, "task"); tid != "" {
				ctx.hasPrivateExamRuns = true
			}
			if r.kind == "exam_started" {
				ctx.hasPrivateExamRuns = true
			}
		case "block_settled":
			ctx.isBenchmark = true
			ctx.blocksSettled = append(ctx.blocksSettled, cloneArchiveObject(r.data))
		case "score_saved":
			ctx.isBenchmark = true
		}
	}
	if fileCfg := readArchiveJSONFile(filepath.Join(state, "frozen/scenario/scenario.json")); fileCfg != nil {
		ctx.scenarioCfg = fileCfg
		if fileCfg["mode"] == benchmark.ProjectMode {
			ctx.isBenchmark = true
		}
	}
	if cmpSpec := readArchiveJSONFile(filepath.Join(state, "frozen/spec.json")); cmpSpec != nil {
		ctx.compareSpec = cmpSpec
		ctx.isBenchmark, ctx.isCompare = true, true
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
	collectBenchmarkSecrets(ctx)
	ctx.experimentID = resolveArchiveExperimentID(state, ctx.expStarted, facts.scenario != nil)
	if ctx.isCompare && ctx.expStarted == nil && ctx.compareReg != nil {
		if eid, _ := ctx.compareReg["evaluation_id"].(string); eid != "" {
			ctx.experimentID = eid
		}
	}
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
	if ctx.isBenchmark {
		cfg["mode"] = benchmark.ProjectMode
	}
	if ctx.scenarioCfg != nil {
		cleaned := ctx.scrubValue("", ctx.scenarioCfg)
		if m, ok := cleaned.(Object); ok {
			for k, v := range m {
				switch {
				case k == "exam":
					cfg["exam"] = scrubArchiveExamConfig(v)
				case ctx.isBenchmark && !ctx.opts.AuthorizedPrivate && (k == "pack" || k == "pack_id"):
					continue
				case ctx.isBenchmark && !ctx.opts.AuthorizedPrivate && k == "tasks":
					cfg["tasks"] = filterPublicArchiveTasks(ctx, v)
				default:
					cfg[k] = v
				}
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
		cleaned := ctx.scrubValue("", diskLock).(Object)
		enrichBenchmarkLockInputs(ctx, cleaned)
		return cleaned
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
				inputs["researcher"] = ctx.scrubValue("", res)
			}
			if exp, ok := rawAssets["experience"].([]any); ok {
				assets["experience"] = ctx.scrubValue("", exp)
			}
			if skList, ok := rawAssets["skills"].([]any); ok {
				assets["skills"] = ctx.scrubValue("", skList)
			}
			if mp, ok := rawAssets["memory_pack"].(Object); ok {
				assets["memory_pack"] = ctx.scrubValue("", mp)
			}
		} else {
			if exp, ok := planInputs["experience"].([]any); ok && len(exp) > 0 {
				assets["experience"] = ctx.scrubValue("", exp)
			}
			if skList, ok := planInputs["skills"].([]any); ok && len(skList) > 0 {
				assets["skills"] = ctx.scrubValue("", skList)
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
	enrichBenchmarkLockInputs(ctx, lock)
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
	if ctx.planAccepted == nil && ctx.expStarted == nil && !ctx.isCompare {
		return Object{"schema_version": 1, "experiment": ctx.experimentID, "status": "unrecorded"}
	}
	plan := Object{"schema_version": 1, "experiment": ctx.experimentID}
	if ctx.isBenchmark {
		plan["mode"] = benchmark.ProjectMode
	}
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
		if pi, ok := ctx.planAccepted["inputs"].(Object); ok {
			if cid := archiveString(pi, "condition_id"); cid != "" {
				plan["condition_id"] = archivePrefixHash(cid)
			}
			if eid := archiveString(pi, "evaluation_id"); eid != "" {
				plan["evaluation_id"] = archivePrefixHash(eid)
			}
			if ppid := archiveString(pi, "public_pack_id"); ppid != "" {
				plan["public_pack_id"] = archivePrefixHash(ppid)
			}
			if ctx.opts.AuthorizedPrivate {
				if pid := archiveString(pi, "pack_id"); pid != "" {
					plan["pack_id"] = archivePrefixHash(pid)
				}
			}
			if cp, ok := pi["conformance_proof"].(Object); ok && cp != nil {
				plan["conformance"] = ctx.scrubValue("", cp)
			}
		}
	}
	if ctx.compareReg != nil {
		if pid := archiveString(ctx.compareReg, "plan_id"); pid != "" && plan["plan_id"] == nil {
			plan["plan_id"] = archivePrefixHash(pid)
		}
		if eid := archiveString(ctx.compareReg, "evaluation_id"); eid != "" && plan["evaluation_id"] == nil {
			plan["evaluation_id"] = archivePrefixHash(eid)
		}
		if sd := archiveString(ctx.compareReg, "schedule_digest"); sd != "" {
			plan["schedule_digest"] = archivePrefixHash(sd)
		}
		if sp := archiveString(ctx.compareReg, "split"); sp != "" {
			plan["split"] = sp
		}
	}
	if ctx.compareSpec != nil {
		if cid := archiveString(ctx.compareSpec, "condition_id"); cid != "" && plan["condition_id"] == nil {
			plan["condition_id"] = archivePrefixHash(cid)
		}
	}
	if ctx.evalFrozen != nil {
		if evalID := archiveString(ctx.evalFrozen, "evaluation_id"); evalID != "" && plan["evaluation_id"] == nil {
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
	if len(ctx.pairedSlots) > 0 || len(ctx.blocksSettled) > 0 {
		slotsOut := []Object{}
		for _, sl := range ctx.pairedSlots {
			taskID := archiveString(sl, "task")
			area := archiveString(sl, "area")
			if !ctx.opts.AuthorizedPrivate && (ctx.reservedTasks[taskID] || archiveIsExamArea(area)) {
				continue
			}
			row := cloneArchiveObject(sl)
			runID := archiveString(sl, "run")
			if aid := archiveRunIDForArea(area, runID); aid != "" {
				row["archive_run"] = "runs/" + aid
			}
			slotsOut = append(slotsOut, ctx.scrubValue("", row).(Object))
		}
		blocksOut := make([]Object, 0, len(ctx.blocksSettled))
		for _, blk := range ctx.blocksSettled {
			if !ctx.opts.AuthorizedPrivate && archiveBlockIsReserved(ctx, archiveString(blk, "block_id"), archiveString(blk, "task")) {
				continue
			}
			blocksOut = append(blocksOut, ctx.scrubValue("", blk).(Object))
		}
		pairedDoc := Object{
			"schema_version": 1,
			"kind":           "paired_evaluation",
			"blocks_settled": blocksOut,
			"slots":          slotsOut,
		}
		if ctx.compareFin != nil && ctx.compareFin["report"] != nil {
			pairedDoc["report"] = ctx.scrubValue("", ctx.compareFin["report"])
		}
		if err := writeArchiveJSON(filepath.Join(dir, "paired.json"), pairedDoc); err != nil {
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
		cleaned := ctx.scrubValue("", rec)
		raw, err := json.Marshal(cleaned)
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
			if err := writeArchiveJSON(filepath.Join(stage, "assets/skills", name+".json"), ctx.scrubValue("", e)); err != nil {
				return err
			}
		}
	}
	negativeResults := []Object{}
	refusedItems := []Object{}
	for _, r := range ctx.records {
		switch r.kind {
		case "negative_result_recorded":
			negativeResults = append(negativeResults, ctx.scrubValue("", r.data).(Object))
		case "proposal_refused":
			refusedItems = append(refusedItems, ctx.scrubValue("", r.data).(Object))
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
	archiveSafeIDPattern         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	archiveHex64Pattern          = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	archiveEmbeddedDigestPattern = regexp.MustCompile(`(?i)(?:sha256:)?[0-9a-f]{64}`)
	archiveBearerPattern         = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+/=]{8,}`)
	archiveSKPattern             = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{12,}`)
	archiveHBKeyPattern          = regexp.MustCompile(`\bhb_[A-Za-z0-9_\-]{12,}`)
	archiveKeyAssignRegexp       = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|auth[_-]?token|hb_model_key|password|secret)\s*([:=])\s*["']?[^\s"',;]{6,}["']?`)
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
	if lower == "tokens" || strings.HasSuffix(lower, "_tokens") || strings.HasPrefix(lower, "tokens_") {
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
	s = archiveHBKeyPattern.ReplaceAllString(s, "[REDACTED]")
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

func collectBenchmarkSecrets(ctx *archiveContext) {
	addSecret := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(ctx.secretStrings, s) {
			ctx.secretStrings = append(ctx.secretStrings, s)
		}
	}
	practiceGroups := map[string]bool{}
	reservedGroups := map[string]bool{}

	if packLock := readArchiveJSONFile(filepath.Join(ctx.state, "frozen/pack", benchmark.LockFile)); packLock != nil {
		ctx.isBenchmark = true
		if ds, _ := packLock["dataset_id"].(string); ds != "" {
			ctx.datasetID = ds
		}
		if tasks, ok := packLock["tasks"].([]any); ok {
			for _, raw := range tasks {
				t, _ := raw.(Object)
				id := archiveString(t, "id")
				sp := archiveString(t, "split")
				grp := archiveString(t, "group")
				if sp == benchmark.SplitReserved {
					if id != "" {
						ctx.reservedTasks[id] = true
						addSecret(id)
					}
					if srcID := archiveString(t, "source_id"); srcID != "" {
						addSecret(srcID)
					}
					if grp != "" {
						reservedGroups[grp] = true
					}
				} else if sp == benchmark.SplitPractice {
					if id != "" {
						ctx.practiceTasks[id] = true
					}
					if grp != "" {
						practiceGroups[grp] = true
					}
				}
			}
		}
	}
	if catDoc := readArchiveJSONFile(filepath.Join(ctx.state, "frozen/pack/data", benchmark.CatalogFile)); catDoc != nil && ctx.isBenchmark {
		if tasks, ok := catDoc["tasks"].([]any); ok {
			for _, raw := range tasks {
				t, _ := raw.(Object)
				if priv := archiveString(t, "private"); priv != "" {
					addSecret(priv)
				}
			}
		}
	}
	if privDir := filepath.Join(ctx.state, "private-scoring"); ctx.isBenchmark {
		_ = filepath.WalkDir(privDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || path == privDir {
				return nil
			}
			if rel, rErr := filepath.Rel(ctx.state, path); rErr == nil {
				addSecret(filepath.ToSlash(rel))
			}
			if !d.IsDir() {
				addSecret(d.Name())
			}
			return nil
		})
	}
	collectSplit := func(splitRoot Object) {
		if splitRoot == nil {
			return
		}
		sp, _ := splitRoot["split"].(Object)
		if sp == nil {
			sp = splitRoot
		}
		if prac, ok := sp["practice"].([]any); ok {
			for _, item := range prac {
				if id, _ := item.(string); id != "" {
					ctx.practiceTasks[id] = true
				}
			}
		}
		for _, key := range []string{"exam", "reserved"} {
			if list, ok := sp[key].([]any); ok {
				for _, item := range list {
					if id, _ := item.(string); id != "" && !ctx.practiceTasks[id] {
						ctx.reservedTasks[id] = true
						if ctx.isBenchmark {
							addSecret(id)
						}
					}
				}
			}
		}
		if grps, ok := sp["groups"].(Object); ok {
			for tid, rawGrp := range grps {
				grp, _ := rawGrp.(string)
				if grp == "" {
					continue
				}
				if ctx.practiceTasks[tid] {
					practiceGroups[grp] = true
				} else if ctx.reservedTasks[tid] {
					reservedGroups[grp] = true
				}
			}
		}
	}
	collectSplit(ctx.split)
	if ctx.scenarioCfg != nil {
		if scSplit, ok := ctx.scenarioCfg["split"].(Object); ok {
			collectSplit(scSplit)
		}
	}
	if ctx.isBenchmark {
		for grp := range reservedGroups {
			if !practiceGroups[grp] {
				addSecret(grp)
			}
		}
	}
	sort.Slice(ctx.secretStrings, func(i, j int) bool {
		return len(ctx.secretStrings[i]) > len(ctx.secretStrings[j])
	})
}

func isArchiveDigestString(s string) bool {
	trimmed := strings.TrimSpace(s)
	if archiveHex64Pattern.MatchString(trimmed) {
		return true
	}
	if rest, ok := strings.CutPrefix(trimmed, "sha256:"); ok && archiveHex64Pattern.MatchString(rest) {
		return true
	}
	return false
}

func isArchiveASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func replaceBoundedNeedle(s, needle, repl string) string {
	if needle == "" || !strings.Contains(s, needle) {
		return s
	}
	var out strings.Builder
	i := 0
	for {
		idx := strings.Index(s[i:], needle)
		if idx < 0 {
			out.WriteString(s[i:])
			break
		}
		pos := i + idx
		end := pos + len(needle)
		leftOK := pos == 0 || !isArchiveASCIIAlnum(s[pos-1])
		rightOK := end == len(s) || !isArchiveASCIIAlnum(s[end])
		if leftOK && rightOK {
			out.WriteString(s[i:pos])
			out.WriteString(repl)
		} else {
			out.WriteString(s[i:end])
		}
		i = end
	}
	return out.String()
}

func hasBoundedNeedle(s, needle string) bool {
	if needle == "" || !strings.Contains(s, needle) {
		return false
	}
	i := 0
	for {
		idx := strings.Index(s[i:], needle)
		if idx < 0 {
			return false
		}
		pos := i + idx
		end := pos + len(needle)
		leftOK := pos == 0 || !isArchiveASCIIAlnum(s[pos-1])
		rightOK := end == len(s) || !isArchiveASCIIAlnum(s[end])
		if leftOK && rightOK {
			return true
		}
		i = end
	}
}

func archiveBlockIsReserved(ctx *archiveContext, blockID, task string) bool {
	if ctx == nil {
		return false
	}
	if task != "" && ctx.reservedTasks[task] {
		return true
	}
	if blockID == "" {
		return false
	}
	if mapped := ctx.blockTasks[blockID]; mapped != "" && ctx.reservedTasks[mapped] {
		return true
	}
	for _, seg := range strings.Split(blockID, "/") {
		if ctx.reservedTasks[seg] {
			return true
		}
	}
	return false
}

func (ctx *archiveContext) scrubSegmentWithoutDigests(seg string) string {
	for _, needle := range ctx.secretStrings {
		seg = replaceBoundedNeedle(seg, needle, "[REDACTED]")
	}
	seg = strings.ReplaceAll(seg, "private-scoring", "[REDACTED_PATH]")
	return seg
}

func (ctx *archiveContext) scrubPublicText(s string) string {
	if isArchiveDigestString(s) {
		return s
	}
	s = scrubArchiveString(s)
	if ctx == nil || !ctx.isBenchmark || ctx.opts.AuthorizedPrivate {
		return s
	}
	matches := archiveEmbeddedDigestPattern.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return ctx.scrubSegmentWithoutDigests(s)
	}
	var out strings.Builder
	cursor := 0
	for _, m := range matches {
		if m[0] > cursor {
			out.WriteString(ctx.scrubSegmentWithoutDigests(s[cursor:m[0]]))
		}
		out.WriteString(s[m[0]:m[1]])
		cursor = m[1]
	}
	if cursor < len(s) {
		out.WriteString(ctx.scrubSegmentWithoutDigests(s[cursor:]))
	}
	return out.String()
}

func (ctx *archiveContext) scrubValue(key string, v any) any {
	if ctx == nil || !ctx.isBenchmark || ctx.opts.AuthorizedPrivate {
		return scrubArchiveValue(key, v)
	}
	if key != "" && archiveSensitiveKey(key) {
		return "[REDACTED]"
	}
	switch x := v.(type) {
	case Object:
		out := Object{}
		for k, val := range x {
			if ctx.reservedTasks[k] {
				continue
			}
			out[ctx.scrubPublicText(k)] = ctx.scrubValue(k, val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = ctx.scrubValue("", item)
		}
		return out
	case string:
		return ctx.scrubPublicText(x)
	default:
		return v
	}
}

func (ctx *archiveContext) containsPublicForbiddenBytes(raw []byte) bool {
	if archiveBearerPattern.Match(raw) || archiveSKPattern.Match(raw) || archiveHBKeyPattern.Match(raw) || archiveKeyAssignRegexp.Match(raw) {
		return true
	}
	stripped := archiveEmbeddedDigestPattern.ReplaceAll(raw, []byte(" "))
	text := string(stripped)
	for _, needle := range ctx.secretStrings {
		if hasBoundedNeedle(text, needle) {
			return true
		}
	}
	return false
}

func filterPublicArchiveTasks(ctx *archiveContext, v any) []any {
	list, ok := v.([]any)
	if !ok {
		return []any{}
	}
	out := []any{}
	for _, item := range list {
		switch t := item.(type) {
		case Object:
			id := archiveString(t, "id")
			if id != "" && ctx.reservedTasks[id] {
				continue
			}
			out = append(out, ctx.scrubValue("", t))
		case string:
			if ctx.reservedTasks[t] {
				continue
			}
			out = append(out, t)
		}
	}
	return out
}

func enrichBenchmarkLockInputs(ctx *archiveContext, lock Object) {
	if !ctx.isBenchmark || lock == nil {
		return
	}
	inputs, _ := lock["inputs"].(Object)
	if inputs == nil {
		inputs = Object{}
		lock["inputs"] = inputs
	}
	if ctx.planAccepted != nil {
		if pi, ok := ctx.planAccepted["inputs"].(Object); ok {
			if cid := archiveString(pi, "condition_id"); cid != "" {
				inputs["condition_id"] = archivePrefixHash(cid)
			}
			if ppid := archiveString(pi, "public_pack_id"); ppid != "" {
				inputs["public_pack_id"] = archivePrefixHash(ppid)
			}
			if ctx.opts.AuthorizedPrivate {
				if pid := archiveString(pi, "pack_id"); pid != "" {
					inputs["pack_id"] = archivePrefixHash(pid)
				}
			}
			if cp, ok := pi["conformance_proof"].(Object); ok && cp != nil {
				inputs["conformance"] = ctx.scrubValue("", cp)
			}
		}
	}
	if ctx.compareReg != nil {
		if pid := archiveString(ctx.compareReg, "plan_id"); pid != "" && lock["plan_id"] == nil {
			lock["plan_id"] = archivePrefixHash(pid)
		}
		if eid := archiveString(ctx.compareReg, "evaluation_id"); eid != "" && inputs["evaluation"] == nil {
			inputs["evaluation"] = Object{"id": archivePrefixHash(eid)}
		}
	}
}

func scrubPublicBenchmarkReport(ctx *archiveContext, rep Object) Object {
	if rep == nil {
		return nil
	}
	cleaned, _ := ctx.scrubValue("", rep).(Object)
	if cleaned == nil {
		return rep
	}
	if sc, ok := cleaned["scenario"].(Object); ok && sc != nil {
		cp := cloneArchiveObject(sc)
		if ex, has := cp["exam"]; has {
			cp["exam"] = scrubArchiveExamConfig(ex)
		}
		if ctx.isBenchmark {
			cp["path"] = "frozen/scenario"
			if examTasks, ok := sc["exam_tasks"].([]any); ok {
				delete(cp, "exam_tasks")
				cp["exam_task_count"] = len(examTasks)
			}
		}
		cleaned["scenario"] = cp
	}
	if ctx.isBenchmark {
		if exams, ok := cleaned["exams"].([]any); ok {
			sanitized := make([]any, 0, len(exams))
			for _, raw := range exams {
				ex, isObj := raw.(Object)
				if !isObj {
					continue
				}
				cp := cloneArchiveObject(ex)
				delete(cp, "tasks")
				delete(cp, "scores")
				delete(cp, "results")
				if comp, ok := cp["comparison"].(Object); ok {
					compCP := cloneArchiveObject(comp)
					if rows, ok := compCP["rows"].([]any); ok {
						newRows := make([]any, 0, len(rows))
						for _, rr := range rows {
							if ro, isRO := rr.(Object); isRO {
								roCP := cloneArchiveObject(ro)
								delete(roCP, "tasks")
								newRows = append(newRows, roCP)
							}
						}
						compCP["rows"] = newRows
					}
					cp["comparison"] = compCP
				}
				sanitized = append(sanitized, cp)
			}
			cleaned["exams"] = sanitized
		}
	}
	return cleaned
}

func writeArchiveLedger(ctx *archiveContext, absState, stage string) error {
	srcLedger := filepath.Join(absState, "ledger/ledger.jsonl")
	if !ctx.isBenchmark {
		return archiveCopyRegularFile(srcLedger, filepath.Join(stage, "ledger/events.jsonl"))
	}
	if ctx.opts.AuthorizedPrivate {
		if err := archiveCopyRegularFile(srcLedger, filepath.Join(stage, "ledger/events.jsonl")); err != nil {
			return err
		}
		if err := archiveCopyRegularFile(srcLedger, filepath.Join(stage, "ledger/ledger.jsonl")); err != nil {
			return err
		}
		if err := archiveCopyRegularFileIfExists(filepath.Join(absState, "ledger/head.json"), filepath.Join(stage, "ledger/head.json")); err != nil {
			return err
		}
		if err := writeArchiveBytes(filepath.Join(stage, "ledger/lock"), nil); err != nil {
			return err
		}
		if isAuthorizedExamDomainState(absState) {
			for _, marker := range []string{"domain.json", "exam-domain.json"} {
				if err := archiveCopyRegularFileIfExists(filepath.Join(absState, marker), filepath.Join(stage, marker)); err != nil {
					return err
				}
			}
			grantsDir := filepath.Join(absState, "grants")
			if info, gErr := os.Lstat(grantsDir); gErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				if err := archiveCopySafeTree(grantsDir, filepath.Join(stage, "grants")); err != nil {
					return err
				}
			}
		} else if ctx.hasPrivateExamRuns {
			// Record authorized-private archive domain marker so owner-only 0700 private
			// archives with reserved/exam runs remain offline-rescorable via Rescore.
			markerDoc := Object{"schema": 1, "kind": "authorized_private_archive", "experiment": ctx.experimentID}
			if err := writeArchiveJSON(filepath.Join(stage, "exam-domain.json"), markerDoc); err != nil {
				return err
			}
		}
		return nil
	}

	// Public benchmark archive: sanitize ledger events so zero reserved raw IDs,
	// private exam runs, or model credentials appear in ledger/events.jsonl.
	var buf bytes.Buffer
	_, err := ledger.Read(filepath.Join(absState, "ledger"), func(rec ledger.Record) error {
		var data Object
		dec := json.NewDecoder(bytes.NewReader(rec.Data))
		dec.UseNumber()
		if err := dec.Decode(&data); err != nil {
			return err
		}
		switch rec.Kind {
		case "exam_started", "exam_run", "exam_finished", "exam_closed",
			"exam_remote_started", "exam_remote_run", "exam_remote_finished":
			return nil
		case "run_started", "launch_intent", "launch_aborted", "agent_started", "submission_saved", "score_saved", "run_finished", "run_aborted", "compare_run":
			area := archiveString(data, "area")
			pool := archiveString(data, "pool")
			task := archiveString(data, "task")
			blockID := archiveString(data, "block_id")
			if archiveIsExamArea(area) || pool == "exam" || archiveBlockIsReserved(ctx, blockID, task) {
				return nil
			}
		case "block_reserved", "block_settled", "block_requeued", "skew_breach", "skew_ack":
			task := archiveString(data, "task")
			blockID := archiveString(data, "block_id")
			if archiveBlockIsReserved(ctx, blockID, task) {
				return nil
			}
		case "split_locked":
			cp := cloneArchiveObject(data)
			if sp, ok := cp["split"].(Object); ok {
				spCP := cloneArchiveObject(sp)
				examList, _ := spCP["exam"].([]any)
				delete(spCP, "exam")
				delete(spCP, "reserved")
				spCP["exam_task_count"] = len(examList)
				if grps, ok := spCP["groups"].(Object); ok {
					gCP := Object{}
					for tid, g := range grps {
						if !ctx.reservedTasks[tid] {
							gCP[tid] = g
						}
					}
					spCP["groups"] = gCP
				}
				cp["split"] = spCP
			}
			data = cp
		case "scenario":
			cp := cloneArchiveObject(data)
			cp["path"] = "frozen/scenario"
			if cfg, ok := cp["config"].(Object); ok {
				cfgCP := cloneArchiveObject(cfg)
				delete(cfgCP, "pack")
				delete(cfgCP, "pack_id")
				if ex, has := cfgCP["exam"]; has {
					cfgCP["exam"] = scrubArchiveExamConfig(ex)
				}
				if tasks, has := cfgCP["tasks"]; has {
					cfgCP["tasks"] = filterPublicArchiveTasks(ctx, tasks)
				}
				if sp, ok := cfgCP["split"].(Object); ok {
					spCP := cloneArchiveObject(sp)
					examList, _ := spCP["exam"].([]any)
					delete(spCP, "exam")
					spCP["exam_task_count"] = len(examList)
					cfgCP["split"] = spCP
				}
				cp["config"] = cfgCP
			}
			data = cp
		case "plan_accepted":
			cp := cloneArchiveObject(data)
			if in, ok := cp["inputs"].(Object); ok {
				inCP := cloneArchiveObject(in)
				delete(inCP, "pack_id")
				if chks, ok := inCP["checks"].(Object); ok {
					chkCP := Object{}
					for tid, v := range chks {
						if !ctx.reservedTasks[tid] {
							chkCP[tid] = v
						}
					}
					inCP["checks"] = chkCP
				}
				cp["inputs"] = inCP
			}
			data = cp
		}
		sanitized := Object{
			"seq":  rec.Seq,
			"time": rec.Time,
			"kind": rec.Kind,
			"data": ctx.scrubValue("", data),
		}
		line, err := json.Marshal(sanitized)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
		return nil
	})
	if err != nil {
		return err
	}
	return writeArchiveBytes(filepath.Join(stage, "ledger/events.jsonl"), buf.Bytes())
}
