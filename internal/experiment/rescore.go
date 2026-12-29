package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

// MandatoryRescoreDisclaimer states the causal boundary of rescoring (Plan D & G4).
const MandatoryRescoreDisclaimer = "Rescoring revises frozen-version grades only and cannot reconstruct what a developer agent would have decided had it received different feedback during development."

// RescoreOptions configures zero-model read-only rescoring (`hb-host bench rescore`).
type RescoreOptions struct {
	SourceState      string
	ExternalManifest string
	Pack             string
	Out              string
	AcceptPlan       string
	Timeout          time.Duration
	Runner           benchmark.Runner
	Plan             *plan.Plan
}

type rescoreItem struct {
	SourceRunUID     string   `json:"source_run_uid"`
	TaskID           string   `json:"task_id"`
	Split            string   `json:"split"`
	Group            string   `json:"group"`
	Arm              string   `json:"arm"`
	Area             string   `json:"area,omitempty"`
	Pool             string   `json:"pool,omitempty"`
	PracticeFeedback bool     `json:"practice_feedback"`
	Available        bool     `json:"available"`
	SubmissionDir    string   `json:"-"`
	SubmissionHash   string   `json:"submission_hash,omitempty"`
	EmptySubmission  bool     `json:"empty_submission,omitempty"`
	OldScore         *float64 `json:"old_score"`
	OldValidity      string   `json:"old_validity,omitempty"`
	OldGradeStatus   string   `json:"old_grade_status,omitempty"`
	OldInfraOK       *bool    `json:"old_infra_ok,omitempty"`
	OldJudgeHash     string   `json:"old_judge_hash,omitempty"`
	NewJudgeHash     string   `json:"new_judge_hash"`
	JudgeChanged     bool     `json:"judge_changed"`
}

func resolveRealAllowMissing(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(abs)
	var tail []string
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return filepath.Clean(real), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator))
}

func normalizePackDir(raw string) string {
	clean := filepath.Clean(raw)
	if filepath.Base(clean) == benchmark.LockFile {
		if info, err := os.Stat(clean); err == nil && info.Mode().IsRegular() {
			return filepath.Dir(clean)
		}
	}
	return raw
}

// Rescore previews or executes zero-model read-only rescoring of frozen
// submissions against a sealed benchmark pack. It never invokes Runtime.solve,
// never starts Solver/Developer, never issues model keys, and never mutates
// source state.
func Rescore(ctx context.Context, opts RescoreOptions) (Object, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	hasSource := strings.TrimSpace(opts.SourceState) != ""
	hasExt := strings.TrimSpace(opts.ExternalManifest) != ""
	switch {
	case strings.TrimSpace(opts.Pack) == "" || strings.TrimSpace(opts.Out) == "":
		return nil, "", errors.New("USAGE_ERROR: --pack and --out are required")
	case hasSource == hasExt:
		return nil, "", errors.New("USAGE_ERROR: specify exactly one of --source-state or --external-manifest")
	}

	packDir := normalizePackDir(opts.Pack)
	pack, err := benchmark.LoadPack(packDir)
	if err != nil {
		return nil, "", err
	}
	outReal, err := resolveRealAllowMissing(opts.Out)
	if err != nil {
		return nil, "", fmt.Errorf("CONFIG_INVALID: %w", err)
	}
	if pathsOverlap(outReal, pack.Root) {
		return nil, "", errors.New("RESCORE_OVERLAP: --out must not overlap --pack")
	}

	var sourceDigest, srcReal string
	var items []rescoreItem
	if hasSource {
		srcReal, err = resolveRealAllowMissing(opts.SourceState)
		if err != nil {
			return nil, "", fmt.Errorf("SOURCE_INVALID: %w", err)
		}
		if pathsOverlap(outReal, srcReal) {
			return nil, "", errors.New("RESCORE_OVERLAP: --out must not overlap --source-state")
		}
		sourceDigest, items, err = discoverStateRescoreItems(srcReal, pack)
		if err != nil {
			return nil, "", err
		}
	} else {
		extReal, err := resolveRealAllowMissing(opts.ExternalManifest)
		if err != nil {
			return nil, "", fmt.Errorf("MANIFEST_INVALID: %w", err)
		}
		if pathsOverlap(outReal, extReal) {
			return nil, "", errors.New("RESCORE_OVERLAP: --out must not overlap --external-manifest")
		}
		sourceDigest, items, err = discoverExternalRescoreItems(extReal, outReal, pack)
		if err != nil {
			return nil, "", err
		}
	}

	verifierProfile, roleCfg, err := verifyRescoreConformance(opts, pack, srcReal)
	if err != nil {
		return nil, "", err
	}

	auditID, previewDoc, nextCmd, err := buildRescorePlan(opts, pack, sourceDigest, verifierProfile, items)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(opts.AcceptPlan) == "" {
		text := fmt.Sprintf("Rescore preview %s: %d submission(s), 0 model calls.\nDisclaimer: %s\nNext: %s",
			auditID, len(items), MandatoryRescoreDisclaimer, strings.Join(nextCmd, " "))
		return previewDoc, text, nil
	}
	if opts.AcceptPlan != auditID {
		return nil, "", fmt.Errorf("PLAN_CHANGED: rescore inputs changed or --accept-plan %q does not match preview %s", opts.AcceptPlan, auditID)
	}
	return executeApprovedRescore(ctx, opts, pack, outReal, auditID, sourceDigest, verifierProfile, roleCfg, items)
}

func verifyRescoreConformance(opts RescoreOptions, pack *benchmark.Pack, srcReal string) (benchmark.ExecutionProfile, *benchmark.RuntimeRoleConfig, error) {
	roleCfg := detectSourceVerifierRole(srcReal)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = benchmark.DefaultCallTimeout
	}
	proofDirs := []string{filepath.Join(filepath.Dir(pack.Root), "proofs")}
	requireConf := pack.Manifest != nil && pack.Manifest.Source == "adapted"

	if p := opts.Plan; p != nil && p.IsBenchmark() && p.Project != nil && p.Project.Pack != nil && p.Project.Pack.Lock.PackID == pack.Lock.PackID {
		confOpts, err := p.VerifierConformanceOptions()
		if err != nil {
			return benchmark.ExecutionProfile{}, nil, err
		}
		vp, err := p.ResolveTaskExecution("", "verifier", "verifier")
		if err != nil {
			return benchmark.ExecutionProfile{}, nil, err
		}
		if rCfg := p.Project.RoleConfig("verifier"); rCfg != nil {
			roleCfg = rCfg
		}
		req, _ := p.Inputs["require_conformance"].(bool)
		if req || (p.Project.Benchmark != nil && p.Project.Benchmark.RequireConformance) {
			requireConf = true
		}
		proofDirs = append([]string{
			filepath.Join(p.Project.Root, "proofs"),
			filepath.Join(p.Project.Root, ".hb", "proofs"),
		}, append(proofDirs, confOpts.ProofDir)...)
		if err := verifyConformanceProofDirs(pack, confOpts, requireConf, opts.Pack, proofDirs...); err != nil {
			return benchmark.ExecutionProfile{}, nil, err
		}
		return vp, roleCfg, nil
	}

	var benchCfg *benchmark.ProjectBenchmarkConfig
	var rtCfg *benchmark.RuntimeConfig
	var samples []benchmark.Sample
	if info, sErr := os.Lstat("project.toml"); sErr == nil && info.Mode().IsRegular() {
		if projRoot, bCfg, rCfg, projSamples, projPackDir, lErr := project.LoadBenchmarkConfigOnly("."); lErr == nil {
			if filepath.Clean(projPackDir) == filepath.Clean(pack.Root) {
				benchCfg = bCfg
				rtCfg = rCfg
				samples = projSamples
				if bCfg != nil && bCfg.RequireConformance {
					requireConf = true
				}
				if rCfg != nil && rCfg.Verifier != nil {
					roleCfg = rCfg.Verifier
				}
				proofDirs = append([]string{
					filepath.Join(projRoot, "proofs"),
					filepath.Join(projRoot, ".hb", "proofs"),
				}, proofDirs...)
			}
		}
	}
	if rtCfg == nil && roleCfg != nil {
		rtCfg = &benchmark.RuntimeConfig{Verifier: roleCfg}
	}
	confOpts, vp, err := benchmark.ResolveVerifierConformanceEnv(pack, benchmark.VerifierConformanceInput{
		Benchmark: benchCfg,
		Runtime:   rtCfg,
		Samples:   samples,
		ProofDir:  proofDirs[len(proofDirs)-1],
		Timeout:   timeout,
	})
	if err != nil {
		return benchmark.ExecutionProfile{}, nil, err
	}
	if err := verifyConformanceProofDirs(pack, confOpts, requireConf, opts.Pack, proofDirs...); err != nil {
		return benchmark.ExecutionProfile{}, nil, err
	}
	return vp, roleCfg, nil
}

func checkCompatibleSubmissionSpec(label string, srcSpec, targetSpec benchmark.SubmissionSpec) error {
	if srcSpec.SymlinkPolicy == "" {
		srcSpec.SymlinkPolicy = "refuse"
	}
	if targetSpec.SymlinkPolicy == "" {
		targetSpec.SymlinkPolicy = "refuse"
	}
	if srcSpec.Kind != targetSpec.Kind {
		return fmt.Errorf("RESCORE_INCOMPATIBLE: %s submission kind %q differs from target pack %q", label, srcSpec.Kind, targetSpec.Kind)
	}
	if !slices.Equal(srcSpec.Paths, targetSpec.Paths) {
		return fmt.Errorf("RESCORE_INCOMPATIBLE: %s submission paths %v differ from target pack %v", label, srcSpec.Paths, targetSpec.Paths)
	}
	if srcSpec.MaxBytes != targetSpec.MaxBytes || srcSpec.MaxFiles != targetSpec.MaxFiles || srcSpec.SymlinkPolicy != targetSpec.SymlinkPolicy {
		return fmt.Errorf("RESCORE_INCOMPATIBLE: %s submission limits/policy (%d bytes, %d files, symlinks=%q) differ from target pack (%d bytes, %d files, symlinks=%q)",
			label, srcSpec.MaxBytes, srcSpec.MaxFiles, srcSpec.SymlinkPolicy, targetSpec.MaxBytes, targetSpec.MaxFiles, targetSpec.SymlinkPolicy)
	}
	return nil
}

func isAuthorizedExamDomainState(srcReal string) bool {
	if srcReal == "" {
		return false
	}
	info, err := os.Lstat(srcReal)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if info.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return false
	}
	for _, marker := range []string{"domain.json", "exam-domain.json", "grants"} {
		if _, mErr := os.Lstat(filepath.Join(srcReal, marker)); mErr == nil {
			return true
		}
	}
	return false
}

func canRescoreReservedOrExam(srcReal string, pack *benchmark.Pack) bool {
	if pack != nil && pack.Lock.Scope == benchmark.ScopeReplay && !pack.Lock.Blind {
		return true
	}
	return isAuthorizedExamDomainState(srcReal)
}

func detectSourceVerifierRole(srcReal string) *benchmark.RuntimeRoleConfig {
	if srcReal == "" {
		return nil
	}
	decodeRole := func(raw any) *benchmark.RuntimeRoleConfig {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil
		}
		backend, _ := m["backend"].(string)
		if backend == "" {
			return nil
		}
		img, _ := m["image"].(string)
		imgID, _ := m["image_id"].(string)
		imgRef, _ := m["image_ref"].(string)
		plat, _ := m["platform"].(string)
		wd, _ := m["workdir"].(string)
		usr, _ := m["user"].(string)
		cpus, _ := practiceNumber(m["cpus"])
		mem, _ := int64Of(m["memory_mib"])
		pids, _ := int64Of(m["pids"])
		netMode, _ := m["network"].(string)
		var entry []string
		if rawEntry, ok := m["entrypoint"].([]any); ok {
			for _, item := range rawEntry {
				if s, ok := item.(string); ok {
					entry = append(entry, s)
				}
			}
		}
		var envMap map[string]string
		if rawEnv, ok := m["env"].(map[string]any); ok && len(rawEnv) > 0 {
			envMap = make(map[string]string, len(rawEnv))
			for k, v := range rawEnv {
				if s, ok := v.(string); ok {
					envMap[k] = s
				}
			}
		}
		return &benchmark.RuntimeRoleConfig{
			Backend: backend, Image: img, ImageID: imgID, ImageRef: imgRef,
			Platform: plat, WorkDir: wd, User: usr, Entrypoint: entry, Env: envMap,
			CPUs: cpus, MemoryMiB: mem, PIDs: pids, Network: netMode,
		}
	}
	for _, p := range []struct {
		file string
		key  string
	}{
		{filepath.Join(srcReal, "frozen", "scenario", "scenario.json"), "runtime"},
		{filepath.Join(srcReal, "frozen", "spec.json"), "roles"},
	} {
		raw, err := os.ReadFile(p.file)
		if err != nil {
			continue
		}
		val, err := identity.Decode(raw)
		obj, _ := val.(map[string]any)
		if err != nil || obj == nil {
			continue
		}
		if rolesMap, ok := obj[p.key].(map[string]any); ok {
			if cfg := decodeRole(rolesMap["verifier"]); cfg != nil {
				return cfg
			}
		}
	}
	return nil
}

func discoverStateRescoreItems(srcReal string, pack *benchmark.Pack) (string, []rescoreItem, error) {
	info, err := os.Stat(srcReal)
	if err != nil || !info.IsDir() {
		return "", nil, fmt.Errorf("SOURCE_INVALID: %s is not a readable directory", srcReal)
	}
	ledgerDir := filepath.Join(srcReal, "ledger")
	if _, err := os.Stat(ledgerDir); err != nil {
		return "", nil, fmt.Errorf("SOURCE_INVALID: missing ledger in %s", srcReal)
	}
	frozenPackDir := filepath.Join(srcReal, "frozen", "pack")
	if _, err := os.Stat(filepath.Join(frozenPackDir, benchmark.LockFile)); err == nil {
		srcPack, lErr := benchmark.LoadPack(frozenPackDir)
		if lErr != nil {
			return "", nil, fmt.Errorf("SOURCE_INVALID: %w", lErr)
		}
		if srcPack.Lock.DatasetID != pack.Lock.DatasetID {
			return "", nil, fmt.Errorf("RESCORE_INCOMPATIBLE: source dataset %q differs from pack dataset %q", srcPack.Lock.DatasetID, pack.Lock.DatasetID)
		}
		if err := checkCompatibleSubmissionSpec("source", srcPack.Manifest.Submission, pack.Manifest.Submission); err != nil {
			return "", nil, err
		}
	}

	allowExamOrReserved := canRescoreReservedOrExam(srcReal, pack)
	var order []string
	byUID := map[string]*rescoreItem{}
	head, err := ledger.Read(ledgerDir, func(rec ledger.Record) error {
		val, dErr := identity.Decode(rec.Data)
		if dErr != nil {
			return dErr
		}
		data, ok := val.(Object)
		if !ok {
			return nil
		}
		switch rec.Kind {
		case "exam_remote_started", "exam_remote_run", "exam_remote_finished":
			return errors.New("EXAM_DOMAIN_UNAUTHORIZED: client state mirrors remote blind-exam records only; run rescore inside the owner-verified 0700 exam-server domain or with an unblinded replay pack")
		case "run_finished":
			area, _ := data["area"].(string)
			runName, _ := data["run"].(string)
			taskID, _ := data["task"].(string)
			if area == "" || runName == "" || taskID == "" {
				return nil
			}
			pool, _ := data["pool"].(string)
			isExamPool := pool == "exam" || area == "exam" || strings.HasPrefix(area, "exam/") || strings.HasPrefix(area, "exams/")
			if isExamPool && !allowExamOrReserved {
				return errors.New("EXAM_DOMAIN_UNAUTHORIZED: rescoring private exam runs requires an unblinded replay pack (scope=\"replay\", blind=false) or the owner-verified 0700 exam-server domain")
			}
			uid, _ := data["run_uid"].(string)
			if uid == "" {
				uid = area + "/runs/" + runName
			}
			catTask, ok := pack.Task(taskID)
			if !ok {
				return fmt.Errorf("RESCORE_INCOMPATIBLE: source task %q is not present in target pack", taskID)
			}
			if catTask.Split == benchmark.SplitReserved && !allowExamOrReserved {
				return fmt.Errorf("EXAM_DOMAIN_UNAUTHORIZED: rescoring reserved-split task %q requires an unblinded replay pack (scope=\"replay\", blind=false) or the owner-verified 0700 exam-server domain", taskID)
			}
			newJH, jErr := benchmark.JudgeHash(pack, taskID, "score")
			if jErr != nil {
				return jErr
			}
			arm, _ := data["arm"].(string)
			if arm == "" {
				arm, _ = data["version"].(string)
			}
			if arm == "" {
				arm = "default"
			}
			runDir := filepath.Join(srcReal, area, "runs", runName)
			it := &rescoreItem{
				SourceRunUID:     uid,
				TaskID:           taskID,
				Split:            catTask.Split,
				Group:            catTask.Group,
				Arm:              arm,
				Area:             area,
				Pool:             pool,
				PracticeFeedback: area == "dev" && (pool == "dev" || pool == "baseline"),
				NewJudgeHash:     newJH,
			}
			populateOldRunGrade(it, runDir, data)
			if err := attachFrozenSubmission(it, filepath.Join(runDir, "submission"), pack); err != nil {
				return err
			}
			it.JudgeChanged = it.OldJudgeHash == "" || it.OldJudgeHash != it.NewJudgeHash
			if _, seen := byUID[uid]; !seen {
				order = append(order, uid)
			}
			byUID[uid] = it
		case "compare_run", "exam_run":
			if rec.Kind == "exam_run" && !allowExamOrReserved {
				return errors.New("EXAM_DOMAIN_UNAUTHORIZED: rescoring exam_run records requires an unblinded replay pack (scope=\"replay\", blind=false) or the owner-verified 0700 exam-server domain")
			}
			area, _ := data["area"].(string)
			runName, _ := data["run"].(string)
			uid, _ := data["run_uid"].(string)
			if uid == "" && area != "" && runName != "" {
				uid = area + "/runs/" + runName
			}
			if it := byUID[uid]; it != nil {
				if arm, ok := data["arm"].(string); ok && arm != "" {
					it.Arm = arm
				} else if objName, ok := data["object"].(string); ok && objName != "" {
					it.Arm = objName
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	items := make([]rescoreItem, 0, len(order))
	for _, uid := range order {
		items = append(items, *byUID[uid])
	}
	digest, err := identity.Digest(Object{"kind": "state", "ledger_head": head.Hash, "entries": head.Count})
	return digest, items, err
}

func populateOldRunGrade(it *rescoreItem, runDir string, data Object) {
	if g, err := benchmark.ReadGrade(filepath.Join(runDir, benchmark.GradeFile)); err == nil {
		it.OldScore = g.RawScore
		it.OldValidity = g.Validity
		it.OldGradeStatus = g.GradeStatus
		ok := g.InfraOK
		it.OldInfraOK = &ok
		it.OldJudgeHash = g.JudgeHash
		return
	}
	if sc, ok := practiceNumber(data["score"]); ok {
		it.OldScore = &sc
		it.OldGradeStatus = benchmark.GradeGraded
		t := true
		it.OldInfraOK = &t
	} else if sv := scoreValue(runDir); sv != nil {
		if sc, ok := practiceNumber(sv); ok {
			it.OldScore = &sc
			it.OldGradeStatus = benchmark.GradeGraded
			t := true
			it.OldInfraOK = &t
		}
	}
	if inv, ok := data["invalid"].(Object); ok {
		if v, _ := inv["verdict"].(string); v == "invalid" {
			it.OldValidity = benchmark.ValidityInvalid
		} else if v == "valid" || v == "no_condition" {
			it.OldValidity = benchmark.ValidityValid
		}
	}
}

func attachFrozenSubmission(it *rescoreItem, subDir string, pack *benchmark.Pack) error {
	wantBase, err := pack.BaselineHash(it.TaskID)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(subDir, benchmark.SubmissionManifestFile)); errors.Is(err, os.ErrNotExist) {
		it.Available = false
		return nil
	} else if err != nil {
		return err
	}
	sub, err := benchmark.ReadSubmission(subDir)
	if err != nil {
		return fmt.Errorf("RESCORE_INCOMPATIBLE: %s: %w", it.SourceRunUID, err)
	}
	if sub.BaseHash != wantBase {
		return fmt.Errorf("RESCORE_INCOMPATIBLE: %s submission baseline hash %s differs from target pack baseline %s", it.SourceRunUID, sub.BaseHash, wantBase)
	}
	if err := checkCompatibleSubmissionSpec(it.SourceRunUID, sub.Spec, pack.Manifest.Submission); err != nil {
		return err
	}
	it.Available = true
	it.SubmissionDir = subDir
	it.SubmissionHash = sub.Digest
	it.EmptySubmission = sub.Empty
	return nil
}

type externalManifestEntry struct {
	RunUID           string   `json:"run_uid"`
	TaskID           string   `json:"task_id"`
	SubmissionDir    string   `json:"submission_dir,omitempty"`
	Arm              string   `json:"arm,omitempty"`
	Split            string   `json:"split,omitempty"`
	OldScore         *float64 `json:"old_score,omitempty"`
	OldValidity      string   `json:"old_validity,omitempty"`
	OldJudgeHash     string   `json:"old_judge_hash,omitempty"`
	PracticeFeedback bool     `json:"practice_feedback,omitempty"`
}

func discoverExternalRescoreItems(extReal, outReal string, pack *benchmark.Pack) (string, []rescoreItem, error) {
	raw, err := os.ReadFile(extReal)
	if err != nil {
		return "", nil, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	if _, err := identity.Decode(raw); err != nil {
		return "", nil, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	fileDigest, err := identity.File(extReal)
	if err != nil {
		return "", nil, err
	}

	var entries []externalManifestEntry
	var datasetID string
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil, errors.New("MANIFEST_INVALID: empty external manifest")
	}
	if trimmed[0] == '[' {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&entries); err != nil || dec.More() {
			return "", nil, fmt.Errorf("MANIFEST_INVALID: %v", err)
		}
	} else {
		var wrapper struct {
			Schema      int                     `json:"schema"`
			DatasetID   string                  `json:"dataset_id,omitempty"`
			Submissions []externalManifestEntry `json:"submissions"`
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&wrapper); err != nil || dec.More() {
			return "", nil, fmt.Errorf("MANIFEST_INVALID: %v", err)
		}
		if wrapper.Schema != 0 && wrapper.Schema != 1 {
			return "", nil, errors.New("MANIFEST_INVALID: schema must be 1")
		}
		datasetID = wrapper.DatasetID
		entries = wrapper.Submissions
	}
	if datasetID != "" && datasetID != pack.Lock.DatasetID {
		return "", nil, fmt.Errorf("RESCORE_INCOMPATIBLE: manifest dataset %q differs from pack %q", datasetID, pack.Lock.DatasetID)
	}

	baseDir := filepath.Dir(extReal)
	seen := map[string]bool{}
	items := make([]rescoreItem, 0, len(entries))
	for _, e := range entries {
		uid := strings.TrimSpace(e.RunUID)
		taskID := strings.TrimSpace(e.TaskID)
		if uid == "" || taskID == "" || seen[uid] {
			return "", nil, fmt.Errorf("MANIFEST_INVALID: invalid or duplicate run_uid %q", uid)
		}
		seen[uid] = true
		catTask, ok := pack.Task(taskID)
		if !ok {
			return "", nil, fmt.Errorf("RESCORE_INCOMPATIBLE: manifest task %q is not in target pack", taskID)
		}
		if catTask.Split == benchmark.SplitReserved && !canRescoreReservedOrExam("", pack) {
			return "", nil, fmt.Errorf("EXAM_DOMAIN_UNAUTHORIZED: rescoring reserved-split task %q requires an unblinded replay pack (scope=\"replay\", blind=false)", taskID)
		}
		if e.Split != "" && e.Split != catTask.Split {
			return "", nil, fmt.Errorf("RESCORE_INCOMPATIBLE: manifest split %q disagrees with catalog split %q for %s", e.Split, catTask.Split, taskID)
		}
		newJH, err := benchmark.JudgeHash(pack, taskID, "score")
		if err != nil {
			return "", nil, err
		}
		arm := e.Arm
		if arm == "" {
			arm = "imported"
		}
		oldVal := e.OldValidity
		var oldInfra *bool
		oldGS := ""
		if e.OldScore != nil {
			if oldVal == "" {
				oldVal = benchmark.ValidityValid
			}
			oldGS = benchmark.GradeGraded
			t := true
			oldInfra = &t
		}
		it := rescoreItem{
			SourceRunUID:     uid,
			TaskID:           taskID,
			Split:            catTask.Split,
			Group:            catTask.Group,
			Arm:              arm,
			PracticeFeedback: e.PracticeFeedback,
			OldScore:         e.OldScore,
			OldValidity:      oldVal,
			OldGradeStatus:   oldGS,
			OldInfraOK:       oldInfra,
			OldJudgeHash:     e.OldJudgeHash,
			NewJudgeHash:     newJH,
		}
		if strings.TrimSpace(e.SubmissionDir) != "" {
			subPath := e.SubmissionDir
			if !filepath.IsAbs(subPath) {
				subPath = filepath.Join(baseDir, subPath)
			}
			subReal, rErr := resolveRealAllowMissing(subPath)
			if rErr != nil {
				return "", nil, fmt.Errorf("MANIFEST_INVALID: %w", rErr)
			}
			if pathsOverlap(outReal, subReal) {
				return "", nil, errors.New("RESCORE_OVERLAP: --out overlaps imported submission directory")
			}
			if err := attachFrozenSubmission(&it, subReal, pack); err != nil {
				return "", nil, err
			}
		}
		it.JudgeChanged = it.OldJudgeHash == "" || it.OldJudgeHash != it.NewJudgeHash
		items = append(items, it)
	}
	digest, err := identity.Digest(Object{"kind": "external_manifest", "sha256": fileDigest})
	return digest, items, err
}

func buildRescorePlan(opts RescoreOptions, pack *benchmark.Pack, sourceDigest string, verifierProfile benchmark.ExecutionProfile, items []rescoreItem) (string, Object, []string, error) {
	itemPlans := make([]any, len(items))
	missing := []any{}
	judgeDiffs := []any{}
	availableCount := 0
	for i, it := range items {
		row := Object{
			"source_run_uid":    it.SourceRunUID,
			"task_id":           it.TaskID,
			"split":             it.Split,
			"arm":               it.Arm,
			"available":         it.Available,
			"submission_hash":   emptyToNil(it.SubmissionHash),
			"old_judge_hash":    emptyToNil(it.OldJudgeHash),
			"new_judge_hash":    it.NewJudgeHash,
			"judge_changed":     it.JudgeChanged,
			"old_score":         it.OldScore,
			"practice_feedback": it.PracticeFeedback,
		}
		itemPlans[i] = row
		if it.Available {
			availableCount++
		} else {
			missing = append(missing, Object{
				"source_run_uid": it.SourceRunUID,
				"task_id":        it.TaskID,
				"arm":            it.Arm,
				"reason":         "submission_unavailable",
			})
		}
		if it.JudgeChanged {
			judgeDiffs = append(judgeDiffs, Object{
				"source_run_uid": it.SourceRunUID,
				"task_id":        it.TaskID,
				"old_judge_hash": emptyToNil(it.OldJudgeHash),
				"new_judge_hash": it.NewJudgeHash,
			})
		}
	}
	vpDigest, err := verifierProfile.Digest()
	if err != nil {
		return "", nil, nil, err
	}
	planInput := Object{
		"schema":           1,
		"source_digest":    sourceDigest,
		"pack_id":          pack.Lock.PackID,
		"public_pack_id":   pack.Lock.PublicPackID,
		"adapter_digest":   pack.Lock.AdapterDigest,
		"verifier_profile": vpDigest,
		"items":            itemPlans,
	}
	planVal, err := wire(planInput)
	if err != nil {
		return "", nil, nil, err
	}
	auditID, err := identity.Digest(planVal)
	if err != nil {
		return "", nil, nil, err
	}
	nextCmd := []string{"hb-host", "bench", "rescore"}
	if opts.SourceState != "" {
		nextCmd = append(nextCmd, "--source-state", opts.SourceState)
	} else {
		nextCmd = append(nextCmd, "--external-manifest", opts.ExternalManifest)
	}
	nextCmd = append(nextCmd, "--pack", opts.Pack, "--out", opts.Out, "--accept-plan", auditID)
	costScope := Object{"model_calls": 0, "model_tokens": 0, "solver_runs": 0, "developer_runs": 0}
	preview := Object{
		"stage":               "bench_rescore",
		"ready":               true,
		"approved":            false,
		"issues":              []Object{},
		"plan_id":             auditID,
		"audit_id":            auditID,
		"source_digest":       sourceDigest,
		"pack_id":             pack.Lock.PackID,
		"public_pack_id":      pack.Lock.PublicPackID,
		"adapter_digest":      pack.Lock.AdapterDigest,
		"cost_scope":          costScope,
		"submissions":         itemPlans,
		"available_count":     availableCount,
		"missing_submissions": missing,
		"judge_diffs":         judgeDiffs,
		"disclaimer":          MandatoryRescoreDisclaimer,
		"next_action":         "confirm_rescore",
		"next_command":        nextCmd,
	}
	return auditID, preview, nextCmd, nil
}

func rescoreTripleDigest(uid, subHash, judgeHash string) string {
	d, _ := identity.Digest(Object{
		"source_run_uid":  uid,
		"submission_hash": subHash,
		"judge_hash":      judgeHash,
	})
	return d
}

func executeApprovedRescore(
	ctx context.Context, opts RescoreOptions, pack *benchmark.Pack, outReal, auditID, sourceDigest string,
	verifierProfile benchmark.ExecutionProfile, roleCfg *benchmark.RuntimeRoleConfig, items []rescoreItem,
) (Object, string, error) {
	runner := opts.Runner
	if runner == nil {
		if verifierProfile.Backend == benchmark.BackendDocker {
			dr, dErr := benchmark.NewDockerVerifierRunner(benchmark.DockerVerifierOptions{
				Profile:  verifierProfile,
				Role:     roleCfg,
				StateDir: outReal,
				Owner:    "hb-rescore",
			})
			if dErr != nil {
				return nil, "", dErr
			}
			defer dr.Close()
			runner = dr
		} else {
			if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
				return nil, "", errors.New("TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host scorer execution during bench rescore.")
			}
			runner = benchmark.NativeRunner{}
		}
	}
	if err := os.MkdirAll(outReal, 0o700); err != nil {
		return nil, "", err
	}
	lockFile, err := os.OpenFile(filepath.Join(outReal, "rescore.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, "", err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, "", errors.New("ALREADY_RUNNING: rescore audit output directory is in use")
		}
		return nil, "", err
	}

	planPath := filepath.Join(outReal, "audit-plan.json")
	ledgerDir := filepath.Join(outReal, "ledger")
	if _, err := os.Lstat(planPath); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
			return nil, "", err
		}
		meta := Object{"audit_id": auditID, "source_digest": sourceDigest, "pack_id": pack.Lock.PackID, "adapter_digest": pack.Lock.AdapterDigest}
		if err := store(planPath, meta); err != nil {
			return nil, "", err
		}
		raw, _ := identity.Canonical(meta)
		if _, err := ledger.Append(ledgerDir, []ledger.Entry{{Kind: "rescore_started", Data: raw}}); err != nil {
			return nil, "", err
		}
	} else if err != nil {
		return nil, "", err
	} else {
		raw, rErr := os.ReadFile(planPath)
		if rErr != nil {
			return nil, "", rErr
		}
		val, dErr := identity.Decode(raw)
		saved, _ := val.(Object)
		if dErr != nil || saved["audit_id"] != auditID {
			return nil, "", errors.New("PLAN_CHANGED: --out already belongs to a different rescore audit plan")
		}
	}

	settled := map[string]Object{}
	var alreadyFinished bool
	_, err = ledger.Read(ledgerDir, func(rec ledger.Record) error {
		val, dErr := identity.Decode(rec.Data)
		if dErr != nil {
			return dErr
		}
		obj, _ := val.(Object)
		switch rec.Kind {
		case "rescore_item_settled":
			if k, ok := obj["triple_key"].(string); ok && k != "" {
				settled[k] = obj
			}
		case "rescore_finished":
			alreadyFinished = true
		}
		return nil
	})
	if err != nil && !errors.Is(err, ledger.ErrMissing) {
		return nil, "", err
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = benchmark.DefaultCallTimeout
	}
	gradesRoot := filepath.Join(outReal, "grades")
	if err := os.MkdirAll(gradesRoot, 0o700); err != nil {
		return nil, "", err
	}

	rows := make([]any, 0, len(items))
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		tKey := rescoreTripleDigest(it.SourceRunUID, it.SubmissionHash, it.NewJudgeHash)
		gradeDir := filepath.Join(gradesRoot, tKey)
		if prev, ok := settled[tKey]; ok {
			if !it.Available {
				rows = append(rows, prev)
				continue
			}
			if g, gErr := benchmark.ReadGrade(filepath.Join(gradeDir, benchmark.GradeFile)); gErr == nil && g.SubmissionHash == it.SubmissionHash && g.JudgeHash == it.NewJudgeHash {
				rows = append(rows, prev)
				continue
			}
		}

		var row Object
		if !it.Available {
			row = Object{
				"triple_key":            tKey,
				"source_run_uid":        it.SourceRunUID,
				"task_id":               it.TaskID,
				"split":                 it.Split,
				"group":                 it.Group,
				"arm":                   it.Arm,
				"practice_feedback":     it.PracticeFeedback,
				"submission_hash":       nil,
				"old_judge_hash":        emptyToNil(it.OldJudgeHash),
				"new_judge_hash":        it.NewJudgeHash,
				"old_score":             it.OldScore,
				"old_validity":          emptyToNil(it.OldValidity),
				"new_score":             nil,
				"new_validity":          nil,
				"grade_status":          "submission_unavailable",
				"infra_ok":              true,
				"flip":                  "indeterminable",
				"indeterminable_reason": "submission_unavailable",
			}
		} else {
			makeWritableTreeLocal(gradeDir)
			_ = os.RemoveAll(gradeDir)
			g, sErr := benchmark.ScoreSubmission(ctx, pack, it.TaskID, it.SubmissionDir, gradeDir, benchmark.GradeOptions{
				Runner:  runner,
				Timeout: timeout,
			})
			if sErr != nil {
				return nil, "", sErr
			}
			flip, indet := classifyRescoreFlip(pack.Manifest.Score, it, g)
			row = Object{
				"triple_key":            tKey,
				"source_run_uid":        it.SourceRunUID,
				"task_id":               it.TaskID,
				"split":                 it.Split,
				"group":                 it.Group,
				"arm":                   it.Arm,
				"practice_feedback":     it.PracticeFeedback,
				"submission_hash":       g.SubmissionHash,
				"old_judge_hash":        emptyToNil(it.OldJudgeHash),
				"new_judge_hash":        g.JudgeHash,
				"old_score":             it.OldScore,
				"old_validity":          emptyToNil(it.OldValidity),
				"new_score":             g.RawScore,
				"new_validity":          g.Validity,
				"grade_status":          g.GradeStatus,
				"infra_ok":              g.InfraOK,
				"flip":                  flip,
				"indeterminable_reason": emptyToNil(indet),
				"evidence_file":         filepath.Join(gradeDir, benchmark.GradeFile),
			}
		}
		wRow, err := wire(row)
		if err != nil {
			return nil, "", err
		}
		rawRow, err := identity.Canonical(wRow)
		if err != nil {
			return nil, "", err
		}
		if _, err := ledger.Append(ledgerDir, []ledger.Entry{{Kind: "rescore_item_settled", Data: rawRow}}); err != nil {
			return nil, "", err
		}
		rows = append(rows, wRow)
	}
	return finalizeRescoreReport(outReal, ledgerDir, auditID, sourceDigest, pack, rows, alreadyFinished)
}

func classifyRescoreFlip(spec benchmark.ScoreSpec, it rescoreItem, g *benchmark.Grade) (string, string) {
	if !g.InfraOK || g.GradeStatus == benchmark.GradeInfraError {
		reason := g.Reason
		if reason == "" {
			reason = "new_grade_infra_error"
		}
		return "indeterminable", reason
	}
	if it.OldInfraOK != nil && !*it.OldInfraOK {
		return "indeterminable", "old_grade_infra_error"
	}
	if it.OldScore == nil && it.OldValidity == "" && it.OldGradeStatus == "" {
		return "indeterminable", "old_grade_missing"
	}

	oldEff := spec.Failure
	oldValid := it.OldValidity == benchmark.ValidityValid && it.OldScore != nil
	if oldValid {
		oldEff = *it.OldScore
	}
	newEff, ok := g.EffectiveScore(spec)
	if !ok {
		return "indeterminable", "new_grade_unclassifiable"
	}

	tol := 0.0
	if spec.Tolerance != nil {
		tol = *spec.Tolerance
	}
	if spec.PassAt != nil {
		pass := func(val float64, valid bool) bool {
			if !valid {
				return false
			}
			if spec.Direction == "lower" {
				return val <= *spec.PassAt
			}
			return val >= *spec.PassAt
		}
		oldPass := pass(oldEff, oldValid)
		newPass := pass(newEff, g.Validity == benchmark.ValidityValid && g.RawScore != nil)
		if oldPass && !newPass {
			return "pass_to_fail", ""
		}
		if !oldPass && newPass {
			return "fail_to_pass", ""
		}
	}
	if (it.OldValidity != "" && it.OldValidity != g.Validity) || math.Abs(newEff-oldEff) > tol {
		return "score_changed", ""
	}
	return "unchanged", ""
}

func finalizeRescoreReport(outReal, ledgerDir, auditID, sourceDigest string, pack *benchmark.Pack, rows []any, alreadyFinished bool) (Object, string, error) {
	bySplit := map[string]Object{}
	byArm := map[string]Object{}
	affectedPractice := []any{}
	flipsTotal := map[string]int{}

	bumpBucket := func(m map[string]Object, key string, row Object) {
		b := m[key]
		if b == nil {
			b = Object{"total": 0, "rescored": 0, "unavailable": 0, "flips": map[string]int{}, "old_scores": []float64{}, "new_scores": []float64{}}
			m[key] = b
		}
		b["total"] = b["total"].(int) + 1
		if row["grade_status"] == "submission_unavailable" {
			b["unavailable"] = b["unavailable"].(int) + 1
		} else {
			b["rescored"] = b["rescored"].(int) + 1
		}
		flip, _ := row["flip"].(string)
		b["flips"].(map[string]int)[flip]++
		if s, ok := practiceNumber(row["old_score"]); ok {
			b["old_scores"] = append(b["old_scores"].([]float64), s)
		}
		if s, ok := practiceNumber(row["new_score"]); ok {
			b["new_scores"] = append(b["new_scores"].([]float64), s)
		}
	}

	for _, raw := range rows {
		row := raw.(Object)
		split, _ := row["split"].(string)
		arm, _ := row["arm"].(string)
		flip, _ := row["flip"].(string)
		flipsTotal[flip]++
		bumpBucket(bySplit, split, row)
		bumpBucket(byArm, arm, row)
		if row["practice_feedback"] == true && flip != "unchanged" && flip != "indeterminable" {
			affectedPractice = append(affectedPractice, Object{
				"source_run_uid": row["source_run_uid"],
				"task_id":        row["task_id"],
				"arm":            row["arm"],
				"old_score":      row["old_score"],
				"new_score":      row["new_score"],
				"flip":           flip,
			})
		}
	}

	finalizeBuckets := func(m map[string]Object) Object {
		out := Object{}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			b := m[k]
			flipsObj := Object{}
			for fk, fv := range b["flips"].(map[string]int) {
				flipsObj[fk] = fv
			}
			oldList := b["old_scores"].([]float64)
			newList := b["new_scores"].([]float64)
			var oldMean, newMean any
			if len(oldList) > 0 {
				s := 0.0
				for _, v := range oldList {
					s += v
				}
				oldMean = s / float64(len(oldList))
			}
			if len(newList) > 0 {
				s := 0.0
				for _, v := range newList {
					s += v
				}
				newMean = s / float64(len(newList))
			}
			out[k] = Object{
				"total":       b["total"],
				"rescored":    b["rescored"],
				"unavailable": b["unavailable"],
				"old_mean":    oldMean,
				"new_mean":    newMean,
				"flips":       flipsObj,
			}
		}
		return out
	}

	flipsObj := Object{}
	for fk, fv := range flipsTotal {
		flipsObj[fk] = fv
	}
	report := Object{
		"stage":                      "bench_rescore",
		"ready":                      true,
		"approved":                   true,
		"issues":                     []Object{},
		"plan_id":                    auditID,
		"audit_id":                   auditID,
		"out":                        outReal,
		"source_digest":              sourceDigest,
		"pack_id":                    pack.Lock.PackID,
		"public_pack_id":             pack.Lock.PublicPackID,
		"adapter_digest":             pack.Lock.AdapterDigest,
		"cost_scope":                 Object{"model_calls": 0, "model_tokens": 0, "solver_runs": 0, "developer_runs": 0},
		"runs":                       rows,
		"flips":                      flipsObj,
		"by_split":                   finalizeBuckets(bySplit),
		"by_arm":                     finalizeBuckets(byArm),
		"affected_practice_feedback": affectedPractice,
		"disclaimer":                 MandatoryRescoreDisclaimer,
		"next_action":                "review_rescore",
	}
	wReport, err := wire(report)
	if err != nil {
		return nil, "", err
	}
	rawJSON, err := json.MarshalIndent(wReport, "", "  ")
	if err != nil {
		return nil, "", err
	}
	if err := configfile.Replace(filepath.Join(outReal, "rescore.json"), append(rawJSON, '\n')); err != nil {
		return nil, "", err
	}
	if !alreadyFinished {
		finRaw, _ := identity.Canonical(Object{"audit_id": auditID, "total": len(rows), "flips": flipsObj})
		if _, err := ledger.Append(ledgerDir, []ledger.Entry{{Kind: "rescore_finished", Data: finRaw}}); err != nil {
			return nil, "", err
		}
	}
	text := fmt.Sprintf("Rescored %d run(s) into %s (0 model calls; %d affected practice feedback).\nDisclaimer: %s",
		len(rows), outReal, len(affectedPractice), MandatoryRescoreDisclaimer)
	return wReport, text, nil
}
