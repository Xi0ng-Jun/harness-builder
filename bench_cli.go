package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/pelletier/go-toml/v2"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

// BenchRescoreOptions carries parsed flags for `hb-host bench rescore` so
// Wave 2B's `internal/experiment/rescore.go` can plug in without altering CLI
// flag parsing or JSON error envelopes.
type BenchRescoreOptions struct {
	SourceState    string
	Pack           string
	Out            string
	AcceptPlan     string
	ImportManifest string
	Site           string
	JSON           bool
}

// benchRescoreHandler is the seam wired by Wave 2B for zero-model rescoring.
var benchRescoreHandler = defaultBenchRescoreHandler

func defaultBenchRescoreHandler(ctx context.Context, opts BenchRescoreOptions) (plan.Object, string, error) {
	return experiment.Rescore(ctx, experiment.RescoreOptions{
		SourceState:      opts.SourceState,
		ExternalManifest: opts.ImportManifest,
		Pack:             opts.Pack,
		Out:              opts.Out,
		AcceptPlan:       opts.AcceptPlan,
	})
}

var benchCodeTag = regexp.MustCompile(`^[A-Z][A-Z_0-9]+$`)

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ",") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func benchCLI(args []string) (int, bool) {
	rest := args
	jsonMode := false
	siteGiven := ""
	for len(rest) > 0 {
		switch {
		case rest[0] == "--json":
			jsonMode = true
			rest = rest[1:]
		case rest[0] == "--site" && len(rest) > 1:
			siteGiven = rest[1]
			rest = rest[2:]
		case strings.HasPrefix(rest[0], "--site="):
			siteGiven = strings.TrimPrefix(rest[0], "--site=")
			rest = rest[1:]
		default:
			goto dispatch
		}
	}
dispatch:
	if len(rest) == 0 || rest[0] != "bench" {
		return 0, false
	}
	sub := rest[1:]
	if len(sub) > 0 && sub[0] == "--json" {
		jsonMode = true
		sub = sub[1:]
	}
	if len(sub) == 0 {
		return benchFail(jsonMode, "bench", "USAGE_ERROR", "Use bench prepare, bench check, bench lock-images, or bench rescore.", "resolve_issues", 2), true
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	switch sub[0] {
	case "prepare":
		return runBenchPrepare(ctx, sub[1:], jsonMode), true
	case "check":
		return runBenchCheck(ctx, sub[1:], siteGiven, jsonMode), true
	case "lock-images":
		return runBenchLockImages(ctx, sub[1:], jsonMode), true
	case "rescore":
		return runBenchRescore(ctx, sub[1:], siteGiven, jsonMode), true
	default:
		return benchFail(jsonMode, "bench", "USAGE_ERROR", fmt.Sprintf("unknown bench subcommand %q; use prepare, check, lock-images, or rescore", sub[0]), "resolve_issues", 2), true
	}
}

func benchErrorCode(err error, fallback string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "TIME_LIMIT"
	}
	if errors.Is(err, context.Canceled) {
		return "STOPPED"
	}
	if tag, _, ok := strings.Cut(err.Error(), ":"); ok && benchCodeTag.MatchString(tag) {
		return tag
	}
	return fallback
}

func benchEmit(jsonMode bool, data plan.Object, text string, exitCode int) int {
	if jsonMode {
		data["schema_version"] = 1
		if json.NewEncoder(os.Stdout).Encode(data) != nil {
			return 1
		}
		return exitCode
	}
	if exitCode != 0 {
		fmt.Fprintln(os.Stderr, "hb-host:", text)
	} else {
		fmt.Println(text)
	}
	return exitCode
}

func benchFail(jsonMode bool, stage, code, msg, nextAction string, exitCode int) int {
	data := plan.Object{
		"stage":       stage,
		"ready":       false,
		"issues":      []plan.Object{plan.Issue(code, strings.ReplaceAll(stage, "_", "."), msg)},
		"next_action": nextAction,
	}
	return benchEmit(jsonMode, data, msg, exitCode)
}

func normalizeCLIContainerPath(raw, markerFile string) string {
	clean := filepath.Clean(raw)
	if filepath.Base(clean) == markerFile {
		if info, err := os.Stat(clean); err == nil && info.Mode().IsRegular() {
			return filepath.Dir(clean)
		}
	}
	return raw
}

func runBenchPrepare(ctx context.Context, args []string, jsonMode bool) int {
	const stage = "bench_prepare"
	const usage = "USAGE_ERROR: Use bench prepare --adapter DIR --source DIR --out DIR [--allow-dynamic] [--require-disjoint-groups]."
	fs := flag.NewFlagSet("bench prepare", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	adapter := fs.String("adapter", "", "adapter directory")
	source := fs.String("source", "", "raw source directory")
	out := fs.String("out", "", "destination pack directory")
	allowDynamic := fs.Bool("allow-dynamic", false, "allow dynamic commands.prepare")
	requireDisjoint := fs.Bool("require-disjoint-groups", false, "require disjoint groups across splits")
	timeout := fs.Duration("timeout", benchmark.DefaultCallTimeout, "prepare command timeout")
	jsonFlag := fs.Bool("json", false, "json output")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return benchFail(jsonMode || *jsonFlag, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	jsonMode = jsonMode || *jsonFlag
	if strings.TrimSpace(*adapter) == "" || strings.TrimSpace(*source) == "" || strings.TrimSpace(*out) == "" {
		return benchFail(jsonMode, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	adapterDir := normalizeCLIContainerPath(*adapter, benchmark.ManifestFile)
	m, err := benchmark.LoadManifest(adapterDir)
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "ADAPTER_INVALID"), err.Error(), "resolve_issues", 1)
	}
	if len(m.Commands.Prepare) > 0 {
		if !*allowDynamic {
			return benchFail(jsonMode, stage, "PREPARE_UNTRUSTED", "PREPARE_UNTRUSTED: adapter declares commands.prepare; pass --allow-dynamic and set HB_TRUSTED_NATIVE=1 after reviewing the adapter.", "review_adapter", 1)
		}
		if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
			return benchFail(jsonMode, stage, "TRUSTED_NATIVE_REQUIRED", "TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution of commands.prepare.", "set_trusted_native", 1)
		}
	}
	absOut, err := filepath.Abs(*out)
	if err != nil {
		return benchFail(jsonMode, stage, "CONFIG_INVALID", err.Error(), "resolve_issues", 1)
	}
	if _, err := os.Lstat(absOut); !errors.Is(err, os.ErrNotExist) {
		return benchFail(jsonMode, stage, "DEST_EXISTS", fmt.Sprintf("DEST_EXISTS: %s already exists", *out), "choose_new_out", 1)
	}
	if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
		return benchFail(jsonMode, stage, "CONFIG_INVALID", err.Error(), "resolve_issues", 1)
	}
	pack, err := benchmark.Prepare(ctx, adapterDir, *source, *out, benchmark.PrepareOptions{
		AllowDynamic:          *allowDynamic,
		RequireDisjointGroups: *requireDisjoint,
		Timeout:               *timeout,
	})
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "PREPARE_FAILED"), err.Error(), "resolve_issues", 1)
	}
	prac := len(pack.Lock.Split[benchmark.SplitPractice])
	res := len(pack.Lock.Split[benchmark.SplitReserved])
	nextCmd := []string{"hb-host", "bench", "check", "--pack", *out, "--conformance", "all"}
	data := plan.Object{
		"stage":          stage,
		"ready":          true,
		"issues":         []plan.Object{},
		"pack":           *out,
		"pack_root":      pack.Root,
		"pack_id":        pack.Lock.PackID,
		"public_pack_id": pack.Lock.PublicPackID,
		"scope":          pack.Lock.Scope,
		"dataset_id":     pack.Lock.DatasetID,
		"revision":       pack.Lock.Revision,
		"adapter_digest": pack.Lock.AdapterDigest,
		"catalog_digest": pack.Lock.CatalogDigest,
		"tasks":          plan.Object{"practice": prac, "reserved": res, "total": len(pack.Lock.Tasks)},
		"group_overlap":  pack.Lock.GroupOverlap,
		"next_action":    "bench_check",
		"next_command":   nextCmd,
	}
	text := fmt.Sprintf("Prepared pack %s (public %s) at %s (%d practice, %d reserved).\nNext: %s",
		pack.Lock.PackID, pack.Lock.PublicPackID, pack.Root, prac, res, strings.Join(nextCmd, " "))
	return benchEmit(jsonMode, data, text, 0)
}

func runBenchCheck(ctx context.Context, args []string, siteGiven string, jsonMode bool) int {
	const stage = "bench_check"
	const usage = "USAGE_ERROR: Use bench check --pack DIR [--project DIR [--probe-solver PRODUCT]] [--conformance all|none] [--sample FILE] [--allow-dynamic]."
	fs := flag.NewFlagSet("bench check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	packArg := fs.String("pack", "", "sealed pack directory")
	projectArg := fs.String("project", "", "benchmark project directory or project.toml")
	conformanceMode := fs.String("conformance", "none", "conformance mode: all or none")
	probe := fs.String("probe-solver", "", "exercise the Docker solver wrapper for this product, without model calls")
	var sampleFiles multiStringFlag
	fs.Var(&sampleFiles, "sample", "extra conformance sample JSON file")
	allowDynamic := fs.Bool("allow-dynamic", false, "allow dynamic conformance scripts")
	proofDirArg := fs.String("proof-dir", "", "directory for conformance proofs")
	outFile := fs.String("out", "", "optional conformance.json output path")
	timeout := fs.Duration("timeout", benchmark.DefaultCallTimeout, "adapter call timeout")
	verifierBackend := fs.String("verifier-backend", "", "explicit verifier backend override")
	verifierImage := fs.String("verifier-image", "", "explicit locked verifier image ID override")
	verifierPlatform := fs.String("verifier-platform", "", "explicit verifier platform override")
	verifierWorkDir := fs.String("verifier-workdir", "", "explicit verifier workdir override")
	verifierUser := fs.String("verifier-user", "", "explicit verifier user override")
	jsonFlag := fs.Bool("json", false, "json output")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return benchFail(jsonMode || *jsonFlag, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	_ = allowDynamic
	jsonMode = jsonMode || *jsonFlag

	var benchCfg *benchmark.ProjectBenchmarkConfig
	var rtCfg *benchmark.RuntimeConfig
	var allSamples []benchmark.Sample
	var projectRoot string

	if strings.TrimSpace(*projectArg) != "" {
		root, bCfg, rCfg, projSamples, projPackDir, err := project.LoadBenchmarkConfigOnly(*projectArg)
		projectRoot = root
		if err != nil {
			return benchFail(jsonMode, stage, benchErrorCode(err, "BENCHMARK_CONFIG"), err.Error(), "resolve_issues", 1)
		}
		benchCfg, rtCfg = bCfg, rCfg
		allSamples = append(allSamples, projSamples...)
		if strings.TrimSpace(*packArg) == "" {
			*packArg = projPackDir
		}
	}

	if strings.TrimSpace(*packArg) == "" || (*conformanceMode != "none" && *conformanceMode != "all") {
		return benchFail(jsonMode, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	packDir := normalizeCLIContainerPath(*packArg, benchmark.LockFile)
	pack, err := benchmark.LoadPack(packDir)
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "PACK_INVALID"), err.Error(), "resolve_issues", 1)
	}

	if strings.TrimSpace(*projectArg) == "" {
		if info, sErr := os.Lstat("project.toml"); sErr == nil && info.Mode().IsRegular() {
			if _, bCfg, rCfg, projSamples, projPackDir, lErr := project.LoadBenchmarkConfigOnly("."); lErr == nil {
				if filepath.Clean(projPackDir) == filepath.Clean(pack.Root) {
					benchCfg, rtCfg = bCfg, rCfg
					allSamples = append(allSamples, projSamples...)
				}
			}
		}
	}

	if *verifierBackend != "" || *verifierImage != "" || *verifierPlatform != "" || *verifierWorkDir != "" || *verifierUser != "" {
		var mergedRT benchmark.RuntimeConfig
		if rtCfg != nil {
			mergedRT = *rtCfg
		}
		var vRole benchmark.RuntimeRoleConfig
		if mergedRT.Verifier != nil {
			vRole = *mergedRT.Verifier
		}
		if *verifierBackend != "" {
			vRole.Backend = *verifierBackend
		} else if vRole.Backend == "" && *verifierImage != "" {
			vRole.Backend = benchmark.BackendDocker
		}
		if *verifierImage != "" {
			vRole.Image = *verifierImage
			vRole.ImageID = ""
		}
		if *verifierPlatform != "" {
			vRole.Platform = *verifierPlatform
		}
		if *verifierWorkDir != "" {
			vRole.WorkDir = *verifierWorkDir
		}
		if *verifierUser != "" {
			vRole.User = *verifierUser
		}
		mergedRT.Verifier = &vRole
		rtCfg = &mergedRT
	}

	cliSamples, err := benchmark.LoadSampleFiles(sampleFiles)
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "SAMPLE_INVALID"), err.Error(), "resolve_issues", 1)
	}
	allSamples = append(allSamples, cliSamples...)

	proofDir := *proofDirArg
	if proofDir == "" {
		proofDir = filepath.Join(filepath.Dir(pack.Root), "proofs")
	}
	confOpts, verifierProfile, err := benchmark.ResolveVerifierConformanceEnv(pack, benchmark.VerifierConformanceInput{
		Benchmark: benchCfg,
		Runtime:   rtCfg,
		Samples:   allSamples,
		ProofDir:  proofDir,
		Timeout:   *timeout,
	})
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "BENCHMARK_CONFIG"), err.Error(), "resolve_issues", 1)
	}

	var probed int
	if *probe != "" {
		if projectRoot == "" {
			return benchFail(jsonMode, stage, "USAGE_ERROR", "--probe-solver requires --project DIR", "resolve_issues", 2)
		}
		p, err := project.Load(projectRoot, siteGiven)
		if err != nil {
			return benchFail(jsonMode, stage, "BENCHMARK_CONFIG", err.Error(), "resolve_issues", 1)
		}
		if p.Pack == nil || p.Pack.Root != pack.Root {
			return benchFail(jsonMode, stage, "BENCHMARK_CONFIG", "solver probe requires the project's own pack", "resolve_issues", 1)
		}
		probed, err = experiment.ProbeDockerSolver(ctx, p, *probe)
		if err != nil {
			return benchFail(jsonMode, stage, "SOLVER_PROBE_FAILED", err.Error(), "resolve_issues", 1)
		}
	}
	emit := func(data plan.Object, text string, code int) int {
		if probed > 0 {
			data["solver_probe"] = plan.Object{"product": *probe, "environments": probed, "status": "passed"}
			text += fmt.Sprintf(" Docker solver %s: %d environments passed startup probe.", *probe, probed)
		}
		return benchEmit(jsonMode, data, text, code)
	}
	if *conformanceMode == "none" {
		proofKey, err := benchmark.ProofKey(pack, confOpts)
		if err != nil {
			return benchFail(jsonMode, stage, benchErrorCode(err, "PACK_INVALID"), err.Error(), "resolve_issues", 1)
		}
		status := benchmark.ConformanceUnverified
		uncovered := []string{}
		if rep, err := benchmark.VerifyProof(proofDir, pack, confOpts); err == nil {
			status = rep.Status
			uncovered = rep.Uncovered
		}
		data := plan.Object{
			"stage":          stage,
			"pack":           *packArg,
			"pack_id":        pack.Lock.PackID,
			"public_pack_id": pack.Lock.PublicPackID,
			"scope":          pack.Lock.Scope,
			"source":         pack.Manifest.Source,
			"conformance":    status,
			"proof_key":      proofKey,
			"uncovered":      uncovered,
			"mismatch":       []any{},
			"ready":          true,
			"issues":         []plan.Object{},
			"next_action":    "plan",
		}
		text := fmt.Sprintf("Pack %s verified (scope=%s, conformance=%s, proof_key=%s).", pack.Lock.PackID, pack.Lock.Scope, status, proofKey)
		return emit(data, text, 0)
	}

	if verifierProfile.Backend == benchmark.BackendDocker {
		var roleCfg *benchmark.RuntimeRoleConfig
		if rtCfg != nil {
			roleCfg = rtCfg.Verifier
		}
		dr, err := benchmark.NewDockerVerifierRunner(benchmark.DockerVerifierOptions{
			Profile: verifierProfile,
			Role:    roleCfg,
			Owner:   "hb-bench-check",
		})
		if err != nil {
			return benchFail(jsonMode, stage, benchErrorCode(err, "DOCKER_UNAVAILABLE"), err.Error(), "resolve_issues", 1)
		}
		defer dr.Close()
		confOpts.Runner = dr
	} else {
		if len(pack.Manifest.Commands.Oracle) > 0 && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
			return benchFail(jsonMode, stage, "TRUSTED_NATIVE_REQUIRED", "TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution during bench check --conformance all.", "set_trusted_native", 1)
		}
		confOpts.Runner = benchmark.NativeRunner{}
	}

	report, err := benchmark.CheckConformance(ctx, pack, confOpts)
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "CONFORMANCE_FAILED"), err.Error(), "resolve_issues", 1)
	}
	if rawReport, mErr := json.MarshalIndent(report, "", "  "); mErr == nil {
		_ = os.MkdirAll(proofDir, 0o700)
		_ = os.WriteFile(filepath.Join(proofDir, "conformance.json"), append(rawReport, '\n'), 0o600)
		if *outFile != "" {
			if mkErr := os.MkdirAll(filepath.Dir(*outFile), 0o700); mkErr != nil {
				return benchFail(jsonMode, stage, "CONFIG_INVALID", mkErr.Error(), "resolve_issues", 1)
			}
			if wErr := os.WriteFile(*outFile, append(rawReport, '\n'), 0o600); wErr != nil {
				return benchFail(jsonMode, stage, "CONFIG_INVALID", wErr.Error(), "resolve_issues", 1)
			}
		}
	}

	mismatches := []benchmark.SampleResult{}
	for _, s := range report.Samples {
		if s.Status == benchmark.SampleMismatch || s.Status == benchmark.SampleInfraError {
			mismatches = append(mismatches, s)
		}
	}
	issues := []plan.Object{}
	ready := false
	nextAction := "resolve_issues"
	exitCode := 1
	switch {
	case !report.InfraOK:
		issues = append(issues, plan.Issue("CONFORMANCE_INFRA_ERROR", "bench.check", "scorer or oracle failed during conformance check"))
	case report.Status == benchmark.ConformanceMismatch:
		issues = append(issues, plan.Issue("CONFORMANCE_MISMATCH", "bench.check", "scorer and independent oracle diverged on one or more samples"))
	case report.Status != benchmark.ConformanceVerified:
		detail := "conformance could not be verified for all tasks and environments"
		if len(report.Uncovered) > 0 {
			detail = strings.Join(report.Uncovered, "; ")
		}
		issues = append(issues, plan.Issue("CONFORMANCE_UNVERIFIED", "bench.check", detail))
	default:
		ready = true
		nextAction = "plan"
		exitCode = 0
	}

	data := plan.Object{
		"stage":          stage,
		"pack":           *packArg,
		"pack_id":        pack.Lock.PackID,
		"public_pack_id": pack.Lock.PublicPackID,
		"scope":          pack.Lock.Scope,
		"source":         report.Source,
		"conformance":    report.Status,
		"infra_ok":       report.InfraOK,
		"proof_key":      report.ProofKey,
		"proof_file":     filepath.Join(proofDir, report.ProofKey+".json"),
		"coverage":       report.Coverage,
		"uncovered":      report.Uncovered,
		"mismatch":       mismatches,
		"samples":        report.Samples,
		"ready":          ready,
		"issues":         issues,
		"next_action":    nextAction,
	}
	text := fmt.Sprintf("Conformance %s for pack %s (covered %d/%d tasks, proof_key=%s).",
		report.Status, pack.Lock.PackID, report.Coverage.Covered, report.Coverage.Total, report.ProofKey)
	return emit(data, text, exitCode)
}

func loadBenchSampleFiles(files []string) ([]benchmark.Sample, error) {
	return benchmark.LoadSampleFiles(files)
}

func runBenchRescore(ctx context.Context, args []string, siteGiven string, jsonMode bool) int {
	const stage = "bench_rescore"
	const usage = "USAGE_ERROR: Use bench rescore --source-state DIR --pack DIR --out DIR [--accept-plan ID] [--external-manifest FILE]."
	fs := flag.NewFlagSet("bench rescore", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sourceState := fs.String("source-state", "", "source experiment or comparison state directory")
	importFile := fs.String("import", "", "controlled external submission import manifest")
	externalManifest := fs.String("external-manifest", "", "controlled external submission import manifest")
	packArg := fs.String("pack", "", "sealed pack directory")
	outArg := fs.String("out", "", "destination audit directory")
	acceptPlan := fs.String("accept-plan", "", "approved rescore audit plan ID")
	jsonFlag := fs.Bool("json", false, "json output")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return benchFail(jsonMode || *jsonFlag, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	jsonMode = jsonMode || *jsonFlag
	manifestArg := strings.TrimSpace(*externalManifest)
	if imp := strings.TrimSpace(*importFile); imp != "" {
		if manifestArg != "" && manifestArg != imp {
			return benchFail(jsonMode, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
		}
		manifestArg = imp
	}
	hasSrc := strings.TrimSpace(*sourceState) != ""
	hasManifest := manifestArg != ""
	if strings.TrimSpace(*packArg) == "" || strings.TrimSpace(*outArg) == "" || hasSrc == hasManifest {
		return benchFail(jsonMode, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	opts := BenchRescoreOptions{
		SourceState:    *sourceState,
		Pack:           *packArg,
		Out:            *outArg,
		AcceptPlan:     *acceptPlan,
		ImportManifest: manifestArg,
		Site:           siteGiven,
		JSON:           jsonMode,
	}
	if benchRescoreHandler == nil {
		return benchFail(jsonMode, stage, "NOT_IMPLEMENTED", "NOT_IMPLEMENTED: bench rescore engine hook is not yet registered (Wave 2B internal/experiment/rescore.go).", "resolve_issues", 1)
	}
	data, text, err := benchRescoreHandler(ctx, opts)
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "RESCORE_REFUSED"), err.Error(), "resolve_issues", 1)
	}
	if data == nil {
		data = plan.Object{"stage": stage, "ready": true, "issues": []plan.Object{}}
	}
	if _, ok := data["stage"]; !ok {
		data["stage"] = stage
	}
	if _, ok := data["issues"]; !ok {
		data["issues"] = []plan.Object{}
	}
	exitCode := 0
	if ready, ok := data["ready"].(bool); ok && !ready {
		exitCode = 1
	}
	return benchEmit(jsonMode, data, text, exitCode)
}

type lockedImageRecord struct {
	Target   string `json:"target"`
	ImageRef string `json:"image_ref,omitempty"`
	ImageID  string `json:"image_id"`
	Platform string `json:"platform"`
}

func runBenchLockImages(ctx context.Context, args []string, jsonMode bool) int {
	const stage = "bench_lock_images"
	const usage = "USAGE_ERROR: Use bench lock-images [--project DIR | --pack DIR] [--lockfile FILE] [--apply]."
	fs := flag.NewFlagSet("bench lock-images", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	projectArg := fs.String("project", "", "benchmark project directory or project.toml")
	packArg := fs.String("pack", "", "source dataset or pack directory")
	lockfileArg := fs.String("lockfile", "", "optional pre-recorded images.lock.json")
	apply := fs.Bool("apply", false, "write locked image_id and platform in place")
	jsonFlag := fs.Bool("json", false, "json output")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return benchFail(jsonMode || *jsonFlag, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	jsonMode = jsonMode || *jsonFlag

	hasProj := strings.TrimSpace(*projectArg) != ""
	hasPack := strings.TrimSpace(*packArg) != ""
	if hasProj && hasPack {
		return benchFail(jsonMode, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	if !hasProj && !hasPack {
		if info, err := os.Lstat("project.toml"); err == nil && info.Mode().IsRegular() {
			*projectArg = "."
			hasProj = true
		} else {
			return benchFail(jsonMode, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
		}
	}

	lockMap := map[string]lockedImageRecord{}
	if strings.TrimSpace(*lockfileArg) != "" {
		if err := readImageLockMap(*lockfileArg, lockMap); err != nil {
			return benchFail(jsonMode, stage, benchErrorCode(err, "LOCKFILE_INVALID"), err.Error(), "resolve_issues", 1)
		}
	}

	var locked []lockedImageRecord
	var targetPath string
	var err error
	if hasProj {
		targetPath, locked, err = lockProjectImages(ctx, *projectArg, lockMap, *apply)
	} else {
		targetPath, locked, err = lockPackImages(ctx, *packArg, lockMap, *apply)
	}
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "IMAGE_LOCK_FAILED"), err.Error(), "resolve_issues", 1)
	}

	data := plan.Object{
		"stage":       stage,
		"ready":       true,
		"issues":      []plan.Object{},
		"target":      targetPath,
		"applied":     *apply,
		"images":      locked,
		"next_action": "plan",
	}
	verb := "Previewed"
	if *apply {
		verb = "Locked"
	}
	text := fmt.Sprintf("%s %d container image(s) for %s.", verb, len(locked), targetPath)
	return benchEmit(jsonMode, data, text, 0)
}

func readImageLockMap(path string, dst map[string]lockedImageRecord) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("LOCKFILE_INVALID: %w", err)
	}
	var doc struct {
		Images map[string]struct {
			DockerImage string `json:"docker_image"`
			ImageRef    string `json:"image_ref"`
			ImageID     string `json:"image_id"`
			Platform    string `json:"platform"`
		} `json:"images"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &doc); err != nil {
		return fmt.Errorf("LOCKFILE_INVALID: %s: %w", path, err)
	}
	for k, v := range doc.Images {
		if !benchmark.IsLockedImageID(v.ImageID) {
			return benchmark.ValidateLockedImageID(v.ImageID, k, "lockfile "+k)
		}
		if err := benchmark.ValidatePlatform(v.Platform); err != nil {
			return err
		}
		ref := v.ImageRef
		if ref == "" {
			ref = v.DockerImage
		}
		if ref == "" {
			ref = k
		}
		rec := lockedImageRecord{ImageRef: ref, ImageID: v.ImageID, Platform: v.Platform}
		dst[k] = rec
		if ref != "" {
			dst[ref] = rec
		}
	}
	return nil
}

func inspectImageLock(ctx context.Context, targetLabel, ref, curID, curPlat string, lockMap map[string]lockedImageRecord) (lockedImageRecord, error) {
	query := ref
	if query == "" {
		query = curID
	}
	if query == "" {
		return lockedImageRecord{}, benchmark.ValidateLockedImageID("", "", targetLabel)
	}
	if rec, ok := lockMap[query]; ok {
		if curPlat != "" && rec.Platform != "" && curPlat != rec.Platform {
			return lockedImageRecord{}, &benchmark.EnvironmentError{
				Code:   benchmark.ErrCodeEnvironmentIncompatible,
				Detail: fmt.Sprintf("%s platform %q conflicts with lockfile platform %q", targetLabel, curPlat, rec.Platform),
			}
		}
		if curID != "" && benchmark.IsLockedImageID(curID) && curID != rec.ImageID {
			return lockedImageRecord{}, &benchmark.EnvironmentError{
				Code:   benchmark.ErrCodeEnvironmentIncompatible,
				Detail: fmt.Sprintf("%s image_id %s conflicts with lockfile image_id %s", targetLabel, curID, rec.ImageID),
			}
		}
		plat := rec.Platform
		if plat == "" {
			plat = curPlat
		}
		return lockedImageRecord{Target: targetLabel, ImageRef: ref, ImageID: rec.ImageID, Platform: plat}, nil
	}

	dockerBin, err := exec.LookPath("docker")
	if err != nil {
		return lockedImageRecord{}, fmt.Errorf("DOCKER_UNAVAILABLE: cannot inspect image %q for %s (docker CLI not found on PATH): %w", query, targetLabel, err)
	}
	out, err := exec.CommandContext(ctx, dockerBin, "image", "inspect", query).CombinedOutput()
	if err != nil {
		return lockedImageRecord{}, fmt.Errorf("DOCKER_UNAVAILABLE: local docker image %q unavailable for %s (%v): %s",
			query, targetLabel, err, strings.TrimSpace(string(out)))
	}
	trimmed := bytes.TrimSpace(out)
	var id, plat string
	var docs []struct {
		ID           string `json:"Id"`
		OS           string `json:"Os"`
		Architecture string `json:"Architecture"`
		Variant      string `json:"Variant"`
	}
	if len(trimmed) > 0 && trimmed[0] == '[' && json.Unmarshal(trimmed, &docs) == nil && len(docs) > 0 {
		id = docs[0].ID
		if docs[0].OS != "" && docs[0].Architecture != "" {
			plat = docs[0].OS + "/" + docs[0].Architecture
			if docs[0].Variant != "" {
				plat += "/" + docs[0].Variant
			}
		}
	} else {
		id = string(trimmed)
	}
	if !benchmark.IsLockedImageID(id) {
		return lockedImageRecord{}, fmt.Errorf("DOCKER_UNAVAILABLE: docker image %q resolved to invalid image ID %q", query, id)
	}
	if curID != "" && benchmark.IsLockedImageID(curID) && curID != id {
		return lockedImageRecord{}, &benchmark.EnvironmentError{
			Code:   benchmark.ErrCodeEnvironmentIncompatible,
			Detail: fmt.Sprintf("%s existing image_id %s conflicts with inspected %s", targetLabel, curID, id),
		}
	}
	if curPlat != "" && plat != "" && curPlat != plat {
		return lockedImageRecord{}, &benchmark.EnvironmentError{
			Code:   benchmark.ErrCodeEnvironmentIncompatible,
			Detail: fmt.Sprintf("%s platform %q conflicts with inspected image platform %q", targetLabel, curPlat, plat),
		}
	}
	if plat == "" {
		plat = curPlat
	}
	if plat == "" {
		plat = "linux/" + runtime.GOARCH
	}
	return lockedImageRecord{Target: targetLabel, ImageRef: ref, ImageID: id, Platform: plat}, nil
}

func lockProjectImages(ctx context.Context, rootOrFile string, lockMap map[string]lockedImageRecord, apply bool) (string, []lockedImageRecord, error) {
	projRoot := rootOrFile
	tomlPath := filepath.Join(projRoot, "project.toml")
	if info, err := os.Lstat(rootOrFile); err == nil && !info.IsDir() {
		tomlPath = rootOrFile
		projRoot = filepath.Dir(rootOrFile)
	}
	if _, err := os.Stat(filepath.Join(projRoot, "images.lock.json")); err == nil && len(lockMap) == 0 {
		if err := readImageLockMap(filepath.Join(projRoot, "images.lock.json"), lockMap); err != nil {
			return "", nil, err
		}
	}
	raw, err := os.ReadFile(tomlPath)
	if err != nil {
		return "", nil, fmt.Errorf("BENCHMARK_CONFIG: %w", err)
	}
	var doc map[string]any
	if err := toml.Unmarshal(raw, &doc); err != nil {
		return "", nil, fmt.Errorf("BENCHMARK_CONFIG: invalid project.toml: %w", err)
	}

	var locked []lockedImageRecord
	lockTable := func(tbl map[string]any, label string, isRoleOrProduct bool) error {
		img, _ := tbl["image"].(string)
		dImg, _ := tbl["docker_image"].(string)
		ref, _ := tbl["image_ref"].(string)
		id, _ := tbl["image_id"].(string)
		plat, _ := tbl["platform"].(string)
		backend, _ := tbl["backend"].(string)

		if isRoleOrProduct && backend != "" && backend != benchmark.BackendDocker {
			return nil
		}
		if img == "" && dImg == "" && ref == "" && id == "" {
			if backend == benchmark.BackendDocker {
				return benchmark.ValidateLockedImageID("", "", label)
			}
			return nil
		}
		effRef := ref
		effID := id
		for _, cand := range []string{dImg, img} {
			if cand == "" {
				continue
			}
			if benchmark.IsLockedImageID(cand) {
				if effID == "" {
					effID = cand
				}
			} else if effRef == "" {
				effRef = cand
			}
		}
		rec, err := inspectImageLock(ctx, label, effRef, effID, plat, lockMap)
		if err != nil {
			return err
		}
		if effRef != "" {
			tbl["image_ref"] = effRef
		}
		tbl["image_id"] = rec.ImageID
		if isRoleOrProduct {
			if _, hasImg := tbl["image"]; hasImg {
				tbl["image"] = rec.ImageID
			}
		} else if img != "" && !benchmark.IsLockedImageID(img) {
			delete(tbl, "image")
		}
		if rec.Platform != "" {
			tbl["platform"] = rec.Platform
		}
		locked = append(locked, rec)
		return nil
	}

	if rt, ok := doc["runtime"].(map[string]any); ok {
		for _, role := range []string{"solver", "developer", "verifier"} {
			if rTbl, ok := rt[role].(map[string]any); ok {
				if err := lockTable(rTbl, "runtime."+role, true); err != nil {
					return "", nil, err
				}
			}
		}
	}
	if bench, ok := doc["benchmark"].(map[string]any); ok {
		if envs, ok := bench["environments"].(map[string]any); ok {
			for _, envID := range sortedMapKeys(envs) {
				if eTbl, ok := envs[envID].(map[string]any); ok {
					if err := lockTable(eTbl, "benchmark.environments."+envID, false); err != nil {
						return "", nil, err
					}
				}
			}
		}
		if prods, ok := bench["products"].(map[string]any); ok {
			for _, prodID := range sortedMapKeys(prods) {
				if pTbl, ok := prods[prodID].(map[string]any); ok {
					if err := lockTable(pTbl, "benchmark.products."+prodID, true); err != nil {
						return "", nil, err
					}
				}
			}
		}
		if mat, ok := bench["matrix"].(map[string]any); ok {
			for _, envID := range sortedMapKeys(mat) {
				pMap, ok := mat[envID].(map[string]any)
				if !ok {
					continue
				}
				for _, prodID := range sortedMapKeys(pMap) {
					mTbl, ok := pMap[prodID].(map[string]any)
					if !ok {
						continue
					}
					if err := lockTable(mTbl, fmt.Sprintf("benchmark.matrix.%s.%s", envID, prodID), false); err != nil {
						return "", nil, err
					}
					for _, role := range []string{"solver", "developer", "verifier"} {
						if subTbl, ok := mTbl[role].(map[string]any); ok {
							if err := lockTable(subTbl, fmt.Sprintf("benchmark.matrix.%s.%s.%s", envID, prodID, role), false); err != nil {
								return "", nil, err
							}
						}
					}
				}
			}
		}
	}

	if apply {
		outBytes, err := toml.Marshal(doc)
		if err != nil {
			return "", nil, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(tomlPath), ".project-lock-")
		if err != nil {
			return "", nil, err
		}
		defer os.Remove(tmp.Name())
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			return "", nil, err
		}
		if _, err := tmp.Write(outBytes); err != nil {
			tmp.Close()
			return "", nil, err
		}
		if err := tmp.Close(); err != nil {
			return "", nil, err
		}
		if err := os.Rename(tmp.Name(), tomlPath); err != nil {
			return "", nil, err
		}
	}
	return tomlPath, locked, nil
}

func lockPackImages(ctx context.Context, packOrSource string, lockMap map[string]lockedImageRecord, apply bool) (string, []lockedImageRecord, error) {
	dir := normalizeCLIContainerPath(packOrSource, benchmark.LockFile)
	isSealed := false
	catPath := filepath.Join(dir, benchmark.CatalogFile)
	if _, err := os.Stat(filepath.Join(dir, benchmark.LockFile)); err == nil {
		isSealed = true
		catPath = filepath.Join(dir, "data", benchmark.CatalogFile)
	}
	if _, err := os.Stat(filepath.Join(dir, "images.lock.json")); err == nil && len(lockMap) == 0 {
		if err := readImageLockMap(filepath.Join(dir, "images.lock.json"), lockMap); err != nil {
			return "", nil, err
		}
	}
	raw, err := os.ReadFile(catPath)
	if err != nil {
		return "", nil, fmt.Errorf("PACK_INVALID: %w", err)
	}
	var cat map[string]any
	if err := json.Unmarshal(raw, &cat); err != nil {
		return "", nil, fmt.Errorf("CATALOG_INVALID: %w", err)
	}
	envs, _ := cat["environments"].(map[string]any)
	var locked []lockedImageRecord
	outImages := map[string]any{}
	for _, envID := range sortedMapKeys(envs) {
		eObj, ok := envs[envID].(map[string]any)
		if !ok {
			continue
		}
		img, _ := eObj["image"].(string)
		dImg, _ := eObj["docker_image"].(string)
		ref, _ := eObj["image_ref"].(string)
		id, _ := eObj["image_id"].(string)
		plat, _ := eObj["platform"].(string)
		backend, _ := eObj["backend"].(string)
		if img == "" && dImg == "" && ref == "" && id == "" && backend != benchmark.BackendDocker {
			continue
		}
		effRef := ref
		if effRef == "" {
			effRef = dImg
		}
		if effRef == "" && !benchmark.IsLockedImageID(img) {
			effRef = img
		}
		effID := id
		if effID == "" && benchmark.IsLockedImageID(img) {
			effID = img
		}
		rec, err := inspectImageLock(ctx, "catalog.environments."+envID, effRef, effID, plat, lockMap)
		if err != nil {
			return "", nil, err
		}
		eObj["image_id"] = rec.ImageID
		if rec.ImageRef != "" {
			eObj["image_ref"] = rec.ImageRef
		}
		if rec.Platform != "" {
			eObj["platform"] = rec.Platform
		}
		outImages[envID] = map[string]any{
			"image_ref": rec.ImageRef,
			"image_id":  rec.ImageID,
			"platform":  rec.Platform,
		}
		locked = append(locked, rec)
	}

	target := dir
	if apply {
		if isSealed {
			return "", nil, errors.New("PACK_SEALED: cannot modify a sealed pack in place; run bench lock-images on the source directory before bench prepare")
		}
		catRaw, err := json.MarshalIndent(cat, "", "  ")
		if err != nil {
			return "", nil, err
		}
		if err := os.WriteFile(catPath, append(catRaw, '\n'), 0o600); err != nil {
			return "", nil, err
		}
		lockDocRaw, err := json.MarshalIndent(map[string]any{"schema": 1, "images": outImages}, "", "  ")
		if err != nil {
			return "", nil, err
		}
		target = filepath.Join(dir, "images.lock.json")
		if err := os.WriteFile(target, append(lockDocRaw, '\n'), 0o600); err != nil {
			return "", nil, err
		}
	}
	return target, locked, nil
}

func sortedMapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
