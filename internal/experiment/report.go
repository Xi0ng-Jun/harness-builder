package experiment

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/ledger"
	"harness-builder/internal/skills"
)

// Collect references in the same ledger pass as costs and comparison data.
type reportFacts struct {
	researchers                      researcherLog
	predictions                      predictionLog
	sides                            map[string]string
	program, scenario, split, inputs Object
	planID, snapshot                 string
	splitSeq                         int
	seconds                          float64
	refs                             map[string][]any
	versions                         []Object
	experiences                      []Object
	reviews                          []any
	refused                          []any
	isBenchmark                      bool
	isCompare                        bool
}

func (f *reportFacts) observe(e ledger.Record, d Object) {
	if f.refs == nil {
		f.refs = make(map[string][]any)
		f.refused = []any{}
	}
	count := func(name string) { f.refs[name] = append(f.refs[name], e.Seq) }
	switch e.Kind {
	case "split_locked":
		f.split, f.splitSeq = d, e.Seq
		f.sides = map[string]string{}
		locked, _ := d["split"].(Object)
		practice, _ := locked["practice"].([]any)
		for _, id := range practice {
			if task, ok := id.(string); ok {
				f.sides[task] = "practice"
			}
		}
	case "scenario":
		cfg, _ := d["config"].(Object)
		if cfg != nil && cfg["mode"] == "benchmark" {
			f.isBenchmark = true
		}
		models, _ := cfg["models"].(Object)
		split, _ := f.split["split"].(Object)
		settings, _ := cfg["solver_settings"].(Object)
		if settings == nil {
			settings = Object{}
		}
		f.scenario = Object{"record": e.Seq, "path": d["path"], "hash": d["hash"], "split_record": f.splitSeq, "split_hash": f.split["hash"], "practice_tasks": split["practice"], "exam_tasks": split["exam"], "solver_model": models["solver"], "developer_model": models["developer"], "limits": cfg["limits"], "solver_settings": settings, "exam": cfg["exam"]}
	case "evaluation_frozen":
		f.program, _ = d["program"].(Object)
		f.snapshot, _ = d["snapshot_hash"].(string)
	case "plan_accepted":
		f.inputs, _ = d["inputs"].(Object)
		f.planID, _ = d["plan_id"].(string)
		if f.inputs != nil && f.inputs["mode"] == "benchmark" {
			f.isBenchmark = true
		}
	case "compare_registered", "compare_finished":
		f.isBenchmark, f.isCompare = true, true
	case "score_saved", "block_settled", "compare_run":
		f.isBenchmark = true
	case "harness_saved":
		f.versions = append(f.versions, d)
	case "experience_saved":
		count("experience")
		f.experiences = append(f.experiences, d)
	case "experience_reviewed":
		f.reviews = append(f.reviews, Object{"record": e.Seq, "material": d["material"], "hash": d["hash"], "decision": d["decision"], "sources": d["sources"]})
	case "dev_session_finished":
		count("sessions")
	case "run_finished":
		invalid, _ := d["invalid"].(Object)
		if invalid["verdict"] == "check_error" {
			count("invalid_checks_failed")
		}
		if d["area"] == "dev" {
			if d["pool"] == "baseline" && d["imported"] != nil {
				count("reused_baseline")
			} else if d["pool"] == "baseline" {
				count("baseline_runs")
			} else {
				count("runs")
			}
		}
	case "run_aborted":
		if d["area"] == "dev" && d["pool"] == "dev" {
			count("runs_aborted")
		}
	case "run_refused":
		if d["area"] == "dev" {
			count("runs_refused")
		}
	case "score_finished":
		if d["area"] == "dev" {
			count("scorings")
		}
	case "enter_finished":
		if d["area"] == "dev" {
			count("environment_commands")
		}
	case "stop_requested":
		count("stops_requested")
	case "material_added":
		count("materials_added")
	case "exam_refused":
		f.refused = append(f.refused, Object{"record": e.Seq, "time": e.Time, "reason": d["reason"]})
	}
	f.predictions.observe(e.Kind, e.Seq, d, f.sides)
	f.researchers.observe(e.Kind, e.Seq, d)
}

func (f *reportFacts) materials(state string) []string {
	problems := []string{}
	if f.inputs == nil {
		return problems
	}
	hashes, ok := f.inputs["materials"].([]any)
	root := filepath.Join(state, "frozen/materials")
	real, err := filepath.EvalSymlinks(root)
	if err != nil || real != root || !ok {
		return []string{"missing or linked frozen materials"}
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != len(hashes) {
		return []string{"frozen material count changed"}
	}
	for i, want := range hashes {
		path := filepath.Join(root, fmt.Sprintf("%06d", i))
		info, err := os.Lstat(path)
		if err == nil && info.IsDir() {
			items, err := os.ReadDir(path)
			if err == nil && len(items) == 1 && items[0].IsDir() {
				if hash, err := identity.Tree(filepath.Join(path, items[0].Name())); err == nil && hash == want {
					continue
				}
			}
		}
		problems = append(problems, fmt.Sprintf("material %d differs from approval", i))
	}
	return problems
}

func (f *reportFacts) build(state string, result Object) Object {
	dev := Object{"scenario_changes": []any{}, "invalid_runs": result["invalid"]}
	for _, name := range []string{"sessions", "baseline_runs", "reused_baseline", "runs", "runs_refused", "runs_aborted", "scorings", "environment_commands", "materials_added", "stops_requested", "invalid_checks_failed"} {
		refs := f.refs[name]
		if refs == nil {
			refs = []any{}
		}
		dev[name] = Object{"count": len(refs), "records": refs}
	}
	dev["sessions"].(Object)["seconds"] = f.seconds
	f.predictions.report(dev)
	f.researchers.report(dev)
	if len(f.experiences) > 0 {
		dev["experience"] = Object{"count": len(f.experiences), "records": f.refs["experience"]}
	}
	if len(f.reviews) > 0 {
		dev["experience_reviews"] = f.reviews
	}
	out := Object{"generated": time.Now().UTC().Format(stamp), "ledger": result["ledger"], "scenario": f.scenario, "materials_problems": f.materials(state), "costs": result["costs"], "delivery": result["delivery"], "development": dev, "exams": result["exams"], "exams_refused": f.refused}
	if result != nil && result["benchmark"] != nil {
		out["benchmark"] = result["benchmark"]
	}
	return out
}

func Status(state string, running bool) (Object, error) {
	var f reportFacts
	result, err := readResults(state, running, &f)
	if err != nil || f.scenario == nil {
		return result, err
	}
	report := f.build(state, result)
	for _, k := range []string{"development", "materials_problems", "exams_refused"} {
		result[k] = report[k]
	}
	if done, ok := result["delivery"].(Object)["delivered"].(Object); ok {
		delete(done, "manifest")
	}
	return result, nil
}

func Verify(state string) (Object, error) {
	var f reportFacts
	_, err := readResults(state, false, &f)
	if err != nil {
		return nil, err
	}
	if f.scenario == nil {
		return nil, errors.New("incomplete experiment")
	}
	materials := f.materials(state)
	broken, frozen := []string{}, []string{}
	if f.inputs != nil && len(f.snapshot) == 64 {
		if _, err := identity.Check(filepath.Join(state, "frozen"), f.inputs, f.planID, f.snapshot); err != nil {
			frozen = append(frozen, err.Error())
		}
		path := filepath.Join(state, "split.lock.json")
		want, err := identity.Canonical(f.split)
		if err != nil {
			return nil, err
		}
		if _, err := identity.File(path); err != nil {
			frozen = append(frozen, "missing or linked split lock")
		} else if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, want) {
			frozen = append(frozen, "split lock changed")
		}
	}
	frozen = append(frozen, verifyLockAndAssets(state, &f)...)
	for _, record := range f.versions {
		v, _ := record["version"].(string)
		if !versionName.MatchString(v) {
			return nil, errors.New("invalid recorded version")
		}
		path := filepath.Join(state, "harness/versions", v)
		if real, err := filepath.EvalSymlinks(path); err == nil && real == path {
			if digest, err := identity.Tree(path); err == nil && digest == record["hash"] && validMeta(path, v, digest) {
				continue
			}
		}
		broken = append(broken, v+": does not match its recorded hash")
	}
	problems := Object{"ledger": []string{}, "materials": materials, "harness_versions": broken}
	if f.inputs["baseline_import"] != nil {
		tasks := []string{}
		for task, side := range f.sides {
			if side == "practice" {
				tasks = append(tasks, task)
			}
		}
		s := &Session{State: state, Log: filepath.Join(state, "ledger")}
		if err := s.importBaseline(f.inputs, tasks, false); err != nil {
			problems["baseline_import"] = []string{err.Error()}
		}
	}
	if len(f.researchers.saved) > 0 {
		issues := []string{}
		for _, meta := range f.researchers.saved {
			if _, err := verifyResearcher(state, meta); err != nil {
				issues = append(issues, fmt.Sprintf("%v: %v", meta["version"], err))
			}
		}
		problems["researcher_versions"] = issues
	}
	if len(f.experiences) > 0 {
		issues := []string{}
		for _, entry := range f.experiences {
			if _, err := knowledge.Verify(state, entry); err != nil {
				issues = append(issues, fmt.Sprintf("%v: %v", entry["version"], err))
			}
		}
		problems["experience_versions"] = issues
	}
	skillsDir := filepath.Join(state, "skills")
	if info, serr := os.Lstat(skillsDir); serr == nil && info.IsDir() {
		if _, lerr := skills.List(skillsDir); lerr != nil {
			problems["skill_versions"] = []string{lerr.Error()}
		}
	}
	if len(frozen) > 0 {
		problems["frozen"] = frozen
	}
	return problems, nil
}

func validMeta(path, version, hash string) bool {
	if _, err := identity.File(path + ".json"); err != nil {
		return false
	}
	raw, err := os.ReadFile(path + ".json")
	if err != nil {
		return false
	}
	value, err := identity.Decode(raw)
	meta, _ := value.(Object)
	return err == nil && meta["version"] == version && meta["hash"] == hash
}

func formatBenchmarkMarkdown(b *strings.Builder, bench Object) {
	if bench == nil {
		return
	}
	b.WriteString("\n## Benchmark\n\n")
	fmt.Fprintf(b, "Mode: `%v` | Condition: `%v` | Evaluation: `%v` | Public pack: `%v`\n",
		bench["mode"], bench["condition_id"], bench["evaluation_id"], bench["public_pack_id"])
	if conf, ok := bench["conformance"].(Object); ok && conf != nil {
		fmt.Fprintf(b, "\nConformance: status=`%v`, source=`%v`, proof_key=`%v`, infra_ok=`%v`.\n",
			conf["status"], conf["source"], conf["proof_key"], conf["infra_ok"])
	}
	if grades, ok := bench["grades"].(Object); ok && grades != nil {
		fmt.Fprintf(b, "\nGrades: graded=%v, valid=%v, invalid=%v, violation=%v, not_graded=%v, infra_error=%v.\n",
			grades["graded"], grades["valid"], grades["invalid"], grades["violation"], grades["not_graded"], grades["infra_error"])
	}
	if paired, ok := bench["paired"].(Object); ok && paired != nil {
		fmt.Fprintf(b, "\nPaired schedule: blocks_settled=%v/%v, runs=%v, skew_breaches=%v, skew_acks=%v.\n",
			paired["blocks_settled"], paired["blocks_reserved"], paired["runs"], paired["skew_breaches"], paired["skew_acks"])
	}
}

// buildReportData computes the report object and Markdown text without writing
// anything to state. WriteReport and Archive share it so both emit identical
// report content.
func buildReportData(state string) (Object, string, reportFacts, Object, error) {
	var f reportFacts
	result, err := readResults(state, false, &f)
	if err != nil {
		return nil, "", f, nil, err
	}
	if f.scenario == nil {
		if f.isCompare && result != nil {
			report := f.build(state, result)
			var b strings.Builder
			fmt.Fprintf(&b, "# Benchmark Comparison %v\n\nGenerated: %s\n\nLedger: %v entries, head `%v`\n",
				result["experiment"], report["generated"], report["ledger"].(Object)["entries"], report["ledger"].(Object)["last_hash"])
			if bench, ok := report["benchmark"].(Object); ok {
				formatBenchmarkMarkdown(&b, bench)
			}
			if costs, ok := report["costs"].(Object); ok {
				if cmpCost, ok := costs["compare"].(Object); ok {
					fmt.Fprintf(&b, "\n## Model usage\n\n| Stage | Requests | Tokens | Records |\n|---|---:|---:|---|\n| compare | %v | %v | %v |\n",
						cmpCost["requests"], cmpCost["total_tokens"], cmpCost["records"])
				}
			}
			return report, b.String(), f, result, nil
		}
		return nil, "", f, result, errors.New("incomplete experiment")
	}
	report := f.build(state, result)
	var b strings.Builder
	fmt.Fprintf(&b, "# Experiment %s\n\nGenerated: %s\n\nLedger: %v entries, head `%v`\n\n", filepath.Base(filepath.Dir(state)), report["generated"], report["ledger"].(Object)["entries"], report["ledger"].(Object)["last_hash"])
	fmt.Fprintf(&b, "Solver: %v. Developer: %v. Scenario record: %v. Split record: %v.\n\nPractice: %v.\n\n", f.scenario["solver_model"], f.scenario["developer_model"], f.scenario["record"], f.splitSeq, f.scenario["practice_tasks"])
	exams := report["exams"].([]any)
	if len(exams) == 0 {
		b.WriteString("No blind exam was performed.\n\n")
	}
	for _, raw := range exams {
		x := raw.(Object)
		fmt.Fprintf(&b, "## Exam %v (%v)\n\n", x["exam"], x["status"])
		if be, ok := x["backend"].(Object); ok && be["isolation"] == "same-user-test" {
			b.WriteString("未隔离（同用户测试，非盲考） / Not isolated (same-user test, not a blind exam).\n\n")
		}
		for _, item := range x["comparison"].(Object)["rows"].([]any) {
			r := item.(Object)
			fmt.Fprintf(&b, "- %v: %v (delta %v, requests %v)\n", r["object"], r["aggregate"], r["delta_text"], r["requests"])
		}
		b.WriteString("\n")
	}
	if p := report["materials_problems"].([]string); len(p) > 0 {
		fmt.Fprintf(&b, "Material verification: %v\n\n", p)
	}
	costs := report["costs"].(Object)
	dev := costs["development"].(Object)
	b.WriteString("## Model usage\n\n| Stage | Requests | Tokens | Records |\n|---|---:|---:|---|\n")
	for _, name := range []string{"access_checks", "baseline", "developer_agent", "runs", "delivery_trials", "compare"} {
		row, ok := costs[name].(Object)
		if !ok {
			if name == "compare" {
				continue
			}
			row = dev[name].(Object)
		}
		fmt.Fprintf(&b, "| %s | %v | %v | %v |\n", name, row["requests"], row["total_tokens"], row["records"])
	}
	if bench, ok := report["benchmark"].(Object); ok {
		formatBenchmarkMarkdown(&b, bench)
	}
	fmt.Fprintf(&b, "\nDevelopment: %.3f seconds, records %v.\n", f.seconds, f.refs["sessions"])
	if research, ok := report["development"].(Object)["researcher"].(Object); ok {
		fmt.Fprintf(&b, "\nSelected researcher: %v.\n", research["selected"])
		for _, launch := range research["sessions"].([]any) {
			row := launch.(Object)
			fmt.Fprintf(&b, "\nSession %v: %v (records %v)", row["session"], row["researcher"], row["records"])
			if row["rolled_back"] == true {
				b.WriteString(", rolled back to r0")
			}
			b.WriteString(".\n")
		}
	}
	for _, entry := range f.predictions.ordered() {
		row := entry.row
		obs := row["prediction"].(Object)
		fmt.Fprintf(&b, "\nPrediction %v on %v: %v (measurement: %v, records %v).\n", row["id"], row["task"], obs["outcome"], obs["actual"], entry.records)
	}
	if named := f.predictions.nomination; named != nil {
		if gaps := named["misses_without_rerun"].([]any); len(gaps) > 0 {
			fmt.Fprintf(&b, "\nMisses without a full rerun at nomination %v: %v.\n", named["version"], gaps)
		}
	}
	if len(f.experiences) > 0 {
		fmt.Fprintf(&b, "\nExperience snapshots for review: %d, records %v.\n", len(f.experiences), f.refs["experience"])
	}
	for _, value := range f.reviews {
		row := value.(Object)
		fmt.Fprintf(&b, "\nMaterial %v: %v (record %v).\n", row["material"], row["decision"], row["record"])
	}
	b.WriteString("\n## Delivery\n\n")
	if done, ok := report["delivery"].(Object)["delivered"].(Object); ok {
		fmt.Fprintf(&b, "%s, record %v, SHA-256 `%s`. Folder verified: %v. Manifest verified: %v.\n", done["version"], done["record"], done["hash"], done["folder_matches_hash"], done["manifest_matches_hash"])
		if done["manifest_matches_hash"] == true {
			fmt.Fprintf(&b, "\n    %s\n", strings.ReplaceAll(done["manifest"].(string), "\n", "\n    "))
		}
	} else {
		b.WriteString("No accepted delivery.\n")
	}
	return report, b.String(), f, result, nil
}

// archiveReportFallback produces a minimal report for incomplete or legacy
// experiments when archiving without modifying state.
func archiveReportFallback(state, experimentID string, result Object, facts *reportFacts) (Object, string) {
	generated := time.Now().UTC().Format(stamp)
	stage := "incomplete"
	var ledgerInfo any
	var costs, delivery, exams any
	if result != nil {
		if s, ok := result["stage"].(string); ok && s != "" {
			stage = s
		}
		ledgerInfo = result["ledger"]
		costs = result["costs"]
		delivery = result["delivery"]
		exams = result["exams"]
	}
	if ledgerInfo == nil {
		ledgerInfo = Object{"entries": 0, "last_hash": "", "problems": []any{}}
	}
	if exams == nil {
		exams = []any{}
	}
	report := Object{
		"generated":          generated,
		"experiment":         experimentID,
		"stage":              stage,
		"incomplete":         true,
		"ledger":             ledgerInfo,
		"scenario":           nil,
		"materials_problems": []string{},
		"costs":              costs,
		"delivery":           delivery,
		"exams":              exams,
	}
	if facts != nil {
		report["exams_refused"] = facts.refused
	}
	var b strings.Builder
	entries, lastHash := any(0), any("")
	if li, ok := ledgerInfo.(Object); ok {
		entries, lastHash = li["entries"], li["last_hash"]
	}
	fmt.Fprintf(&b, "# Experiment %s\n\nGenerated: %s\n\nStatus: %s (incomplete experiment archive)\n\nLedger: %v entries, head `%v`\n\nNo accepted delivery.\n", experimentID, generated, stage, entries, lastHash)
	return report, b.String()
}

func WriteReport(state string) (Object, error) {
	report, markdown, _, _, err := buildReportData(state)
	if err != nil {
		return nil, err
	}
	dir, err := ensure(state, "report")
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	data, text := filepath.Join(dir, "report.json"), filepath.Join(dir, "report.md")
	if err = configfile.Replace(data, append(raw, '\n')); err != nil {
		return nil, err
	}
	if err = configfile.Replace(text, []byte(markdown)); err != nil {
		return nil, err
	}
	return Object{"json": data, "text": text}, nil
}
