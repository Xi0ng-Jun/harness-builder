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
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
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
		return benchFail(jsonMode, "bench", "USAGE_ERROR", "Use bench prepare, bench check, or bench rescore.", "resolve_issues", 2), true
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	switch sub[0] {
	case "prepare":
		return runBenchPrepare(ctx, sub[1:], jsonMode), true
	case "check":
		return runBenchCheck(ctx, sub[1:], jsonMode), true
	case "rescore":
		return runBenchRescore(ctx, sub[1:], siteGiven, jsonMode), true
	default:
		return benchFail(jsonMode, "bench", "USAGE_ERROR", fmt.Sprintf("unknown bench subcommand %q; use prepare, check, or rescore", sub[0]), "resolve_issues", 2), true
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

func runBenchCheck(ctx context.Context, args []string, jsonMode bool) int {
	const stage = "bench_check"
	const usage = "USAGE_ERROR: Use bench check --pack DIR [--conformance all|none] [--sample FILE] [--allow-dynamic]."
	fs := flag.NewFlagSet("bench check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	packArg := fs.String("pack", "", "sealed pack directory")
	conformanceMode := fs.String("conformance", "none", "conformance mode: all or none")
	var sampleFiles multiStringFlag
	fs.Var(&sampleFiles, "sample", "extra conformance sample JSON file")
	allowDynamic := fs.Bool("allow-dynamic", false, "allow dynamic conformance scripts")
	proofDirArg := fs.String("proof-dir", "", "directory for conformance proofs")
	outFile := fs.String("out", "", "optional conformance.json output path")
	timeout := fs.Duration("timeout", benchmark.DefaultCallTimeout, "adapter call timeout")
	jsonFlag := fs.Bool("json", false, "json output")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return benchFail(jsonMode || *jsonFlag, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	_ = allowDynamic
	jsonMode = jsonMode || *jsonFlag
	if strings.TrimSpace(*packArg) == "" || (*conformanceMode != "none" && *conformanceMode != "all") {
		return benchFail(jsonMode, stage, "USAGE_ERROR", usage, "resolve_issues", 2)
	}
	packDir := normalizeCLIContainerPath(*packArg, benchmark.LockFile)
	pack, err := benchmark.LoadPack(packDir)
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "PACK_INVALID"), err.Error(), "resolve_issues", 1)
	}
	samples, err := loadBenchSampleFiles(sampleFiles)
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "SAMPLE_INVALID"), err.Error(), "resolve_issues", 1)
	}
	proofDir := *proofDirArg
	if proofDir == "" {
		proofDir = filepath.Join(filepath.Dir(pack.Root), "proofs")
	}
	confOpts := benchmark.ConformanceOptions{
		ProofDir: proofDir,
		Timeout:  *timeout,
		Samples:  samples,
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
		return benchEmit(jsonMode, data, text, 0)
	}

	if len(pack.Manifest.Commands.Oracle) > 0 && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return benchFail(jsonMode, stage, "TRUSTED_NATIVE_REQUIRED", "TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution during bench check --conformance all.", "set_trusted_native", 1)
	}
	report, err := benchmark.CheckConformance(ctx, pack, confOpts)
	if err != nil {
		return benchFail(jsonMode, stage, benchErrorCode(err, "CONFORMANCE_FAILED"), err.Error(), "resolve_issues", 1)
	}
	if rawReport, mErr := json.MarshalIndent(report, "", "  "); mErr == nil {
		_ = os.WriteFile(filepath.Join(proofDir, "conformance.json"), append(rawReport, '\n'), 0o644)
		if *outFile != "" {
			if mkErr := os.MkdirAll(filepath.Dir(*outFile), 0o755); mkErr != nil {
				return benchFail(jsonMode, stage, "CONFIG_INVALID", mkErr.Error(), "resolve_issues", 1)
			}
			if wErr := os.WriteFile(*outFile, append(rawReport, '\n'), 0o644); wErr != nil {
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
	return benchEmit(jsonMode, data, text, exitCode)
}

type sampleEntryJSON struct {
	Task      string `json:"task"`
	Kind      string `json:"kind"`
	Workspace string `json:"workspace"`
}

func loadBenchSampleFiles(files []string) ([]benchmark.Sample, error) {
	var out []benchmark.Sample
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("SAMPLE_INVALID: %w", err)
		}
		if _, err := identity.Decode(raw); err != nil {
			return nil, fmt.Errorf("SAMPLE_INVALID: %s: %w", file, err)
		}
		baseDir := filepath.Dir(file)
		entries, err := decodeSampleEntries(raw)
		if err != nil {
			return nil, fmt.Errorf("SAMPLE_INVALID: %s: %w", file, err)
		}
		for _, e := range entries {
			if strings.TrimSpace(e.Task) == "" || strings.TrimSpace(e.Kind) == "" || strings.TrimSpace(e.Workspace) == "" {
				return nil, fmt.Errorf("SAMPLE_INVALID: %s: sample requires task, kind, and workspace", file)
			}
			ws := e.Workspace
			if !filepath.IsAbs(ws) {
				ws = filepath.Join(baseDir, ws)
			}
			info, err := os.Stat(ws)
			if err != nil || !info.IsDir() {
				return nil, fmt.Errorf("SAMPLE_INVALID: %s: workspace %q is not a directory", file, e.Workspace)
			}
			out = append(out, benchmark.Sample{Task: e.Task, Kind: e.Kind, Workspace: ws})
		}
	}
	return out, nil
}

func decodeSampleEntries(raw []byte) ([]sampleEntryJSON, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty sample manifest")
	}
	if trimmed[0] == '[' {
		var list []sampleEntryJSON
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&list); err != nil {
			return nil, err
		}
		return list, nil
	}
	var wrapper struct {
		Samples []sampleEntryJSON `json:"samples"`
	}
	decWrap := json.NewDecoder(bytes.NewReader(trimmed))
	decWrap.DisallowUnknownFields()
	if err := decWrap.Decode(&wrapper); err == nil && wrapper.Samples != nil {
		return wrapper.Samples, nil
	}
	var single sampleEntryJSON
	decSingle := json.NewDecoder(bytes.NewReader(trimmed))
	decSingle.DisallowUnknownFields()
	if err := decSingle.Decode(&single); err != nil {
		return nil, err
	}
	return []sampleEntryJSON{single}, nil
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
