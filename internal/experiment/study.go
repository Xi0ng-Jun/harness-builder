package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/products"
	"harness-builder/internal/window"
)

var studyToolPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

var portableStudyTools = []string{"history", "score", "diff", "compare", "restore", "run-many", "wait", "save", "predictions", "researcher", "worker"}

func validateStudyTool(p *plan.Plan, tool string) error {
	if !studyToolPattern.MatchString(tool) {
		return fmt.Errorf("invalid study tool name %q", tool)
	}
	if p != nil && p.Project != nil && (p.Project.Developer.Product == "portable" || products.Builtin(p.Project.Developer.Product)) {
		if !slices.Contains(portableStudyTools, tool) {
			return fmt.Errorf("developer product %s does not declare study tool %q", p.Project.Developer.Product, tool)
		}
		return nil
	}
	if p != nil && p.Project != nil && p.Project.Station != nil {
		if prod, ok := p.Project.Station.Products[p.Project.Developer.Product]; ok && prod.Adapter != "" && !strings.HasPrefix(prod.Adapter, "@builtin/") {
			raw, err := os.ReadFile(filepath.Join(prod.Adapter, "product.json"))
			if err != nil {
				return errors.New("Invalid developer adapter product.json")
			}
			var desc struct {
				StudyTools []string `json:"study_tools"`
			}
			if json.Unmarshal(raw, &desc) != nil {
				return errors.New("Invalid developer adapter product.json")
			}
			if !slices.Contains(desc.StudyTools, tool) {
				return errors.New("Adapter does not declare this study tool")
			}
			return nil
		}
	}
	return errors.New("developer product does not declare study tools")
}

type StudyOptions struct {
	Root, Action, Accept, Experience, Researcher, CompareTool, Version string
	Pairs                                                              int
	IncludeBaseline                                                    bool
	MinDelta, MaxRequests                                              any
	Method                                                             func(string) (Object, error)
}

func sameStudy(a, b any) bool {
	x, err := identity.Digest(a)
	if err != nil {
		return false
	}
	y, err := identity.Digest(b)
	return err == nil && x == y
}

func studySession(p *plan.Plan, path string) *Session {
	return &Session{Plan: p, State: path, Log: filepath.Join(path, "ledger")}
}

func studyLocation(p *plan.Plan, root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return errors.New("expected an absolute study state directory")
	}
	for path := root; path != "/"; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return errors.New("invalid or linked study path")
		}
	}
	if p == nil {
		return nil
	}
	project := p.Project.Root
	if strings.HasPrefix(project+"/", root+"/") || strings.HasPrefix(root, project+"/") && !strings.HasPrefix(root, filepath.Join(project, ".hb/studies")+"/") {
		return errors.New("use a dedicated state outside the project or under .hb/studies/")
	}
	for _, name := range p.Project.Materials.Paths {
		path := p.Project.MaterialPath(name)
		if strings.HasPrefix(path+"/", root+"/") || strings.HasPrefix(root+"/", path+"/") {
			return errors.New("study state overlaps shared material")
		}
	}
	return nil
}

func planStudyRounds(p *plan.Plan, o StudyOptions, prior Object) (rounds []any, transfer Object, compareTool string, err error) {
	compareTool = o.CompareTool
	if compareTool == "" {
		compareTool, _ = prior["compare_tool"].(string)
	}
	if compareTool != "" {
		if o.Experience != "" || o.Researcher != "" || prior["experience"] != nil || prior["researcher"] != nil {
			return nil, nil, "", errors.New("--compare-tool cannot be combined with transfer inputs")
		}
		if err = validateStudyTool(p, compareTool); err != nil {
			return nil, nil, "", err
		}
		transfer = Object{"compare_tool": compareTool}
	} else {
		transfer, err = studyTransfer(p, o.Root, o.Experience, o.Researcher, prior)
		if err != nil {
			return nil, nil, "", err
		}
	}
	names := []string{"default", "research-v1"}
	if len(transfer) > 0 {
		names = []string{"research-v2", "research-v2"}
	}
	methods := map[string]Object{}
	for _, name := range names {
		if methods[name] == nil {
			methods[name], err = o.Method(name)
			if err != nil {
				return nil, nil, "", err
			}
		}
	}
	rounds = make([]any, 0, 2*o.Pairs)
	for pair := 0; pair < o.Pairs; pair++ {
		for i, name := range names {
			spec := Object{"name": fmt.Sprintf("r%03d", len(rounds)+1), "method": name, "method_id": methods[name]["method_id"]}
			if compareTool != "" {
				spec["pair"], spec["arm"], spec["tool"] = pair+1, []string{"without", "with"}[(pair+i)%2], compareTool
			} else if len(transfer) > 0 {
				spec["pair"], spec["arm"] = pair+1, []string{"fresh", "inherited"}[(pair+i)%2]
			}
			rounds = append(rounds, spec)
		}
	}
	return rounds, transfer, compareTool, nil
}

func (o StudyOptions) proposal(p *plan.Plan, prior Object) (Object, error) {
	if p.Experiment != nil || p.Inputs["target"] != "deliver" || p.Session.Read().Reason != "" {
		return nil, errors.New("validate a full project with plan --test before registration")
	}
	if o.Pairs < 1 || o.Pairs > 499 {
		return nil, errors.New("expected 1 to 499 pairs")
	}
	if maxRequests, ok := o.MaxRequests.(int); ok && maxRequests < 0 {
		return nil, errors.New("expected a nonnegative request threshold")
	}
	if !p.IsBenchmark() && o.IncludeBaseline {
		return nil, errors.New("--include-baseline applies only to mode = \"benchmark\" studies")
	}
	if p.IsBenchmark() {
		if err := p.CheckBenchmarkConformance(); err != nil {
			return nil, err
		}
		if p.Project.Protocol == nil {
			return nil, errors.New("PROTOCOL_INVALID: configure [benchmark] protocol in project.toml before running a benchmark study")
		}
	}
	rounds, transfer, _, err := planStudyRounds(p, o, prior)
	if err != nil {
		return nil, err
	}
	firstMethodName := rounds[0].(Object)["method"].(string)
	firstMethod, err := o.Method(firstMethodName)
	if err != nil {
		return nil, err
	}
	budget := maps.Clone(p.Summary["budget"].(Object))
	delete(budget, "exam")
	first, err := p.StudyRound(firstMethod, rounds[0].(Object), "", "")
	if err != nil {
		return nil, err
	}
	budget["wall_seconds"] = first.Experiment["seconds"]
	data := Object{"state": o.Root, "rounds": rounds, "inputs": p.Inputs, "models": p.Summary["models"], "budget_per_round": budget, "missing": "count as undelivered, no score", "min_delta": o.MinDelta, "max_requests": o.MaxRequests}
	if p.IsBenchmark() {
		incBase := o.IncludeBaseline || prior["include_baseline"] == true
		data["mode"] = benchmark.ProjectMode
		data["include_baseline"] = incBase
	}
	maps.Copy(data, transfer)
	id, err := identity.Digest(data)
	if err != nil {
		return nil, err
	}
	data["plan_id"], data["next_action"] = id, "confirm_study"
	return data, nil
}

func (s *Session) studyLog() (*studyStatusLog, error) {
	if real, err := filepath.EvalSymlinks(s.Log); err != nil || real != s.Log {
		return nil, errors.New("missing or linked study ledger")
	}
	h, err := studyStatusRead(s.Log)
	if err != nil {
		return nil, err
	}
	if len(h.records) == 0 {
		return nil, errors.New("empty study ledger")
	}
	s.head = h.records[len(h.records)-1].hash
	s.snapshot = practiceText(h.last["evaluation_frozen"], "snapshot_hash")
	return h, nil
}

func (s *Session) settleStudy() error {
	if _, err := os.Lstat(filepath.Join(s.Log, "pending.jsonl")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	_, err := ledger.Pending(s.Log, s.head, nil)
	return err
}

// Publish the registration, frozen tree and initial ledger as one directory.
// A killed preparation never looks like a partially completed round.
func (o StudyOptions) stage(ctx context.Context, dest *Session, reg Object, marker Object) error {
	parent := filepath.Dir(dest.State)
	if _, err := ensure("/", filepath.Clean(strings.TrimPrefix(parent, "/"))); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".study-")
	if err != nil {
		return err
	}
	defer func() {
		filepath.WalkDir(tmp, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		})
		os.RemoveAll(tmp)
	}()
	s := studySession(dest.Plan, tmp)
	if err = os.Mkdir(s.Log, 0700); err != nil {
		return err
	}
	if marker == nil {
		if err = freezeTransfer(tmp, o.Experience, o.Researcher, reg); err != nil {
			return err
		}
		if err = s.append(event{"study_registered", reg}); err != nil {
			return err
		}
		s.snapshot, err = s.Plan.FreezeStudy(ctx, tmp, reg)
	} else {
		exp := s.Plan.Experiment
		end := window.Earlier(time.Now().Unix()+int64(exp["seconds"].(int)), s.Plan.Project.Deadline)
		if window.Expired(end) {
			return expired
		}
		if err = s.append(event{"experiment_started", Object{"plan_id": s.Plan.ID, "experiment": exp, "deadline": end}}); err != nil {
			return err
		}
		s.snapshot, err = s.Plan.Freeze(ctx, tmp, s.Plan.ID)
	}
	if err != nil {
		return err
	}
	if err = s.initializeAt(o.Version, dest.State); err != nil {
		return err
	}
	if marker != nil {
		if err = s.append(event{"study_round", marker}); err != nil {
			return err
		}
		if marker["arm"] == "inherited" && reg["researcher"] != nil {
			if err = s.seedResearcher(filepath.Join(o.Root, "initial-researcher")); err != nil {
				return err
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return os.Rename(tmp, dest.State)
}

func Study(ctx context.Context, p *plan.Plan, o StudyOptions) (Object, error) {
	if o.Action != "plan" && o.Action != "run" && (o.Experience != "" || o.Researcher != "" || o.CompareTool != "" || o.IncludeBaseline) {
		return nil, errors.New("transfer and compare-tool options apply only to study plan and run")
	}
	if err := studyLocation(p, o.Root); err != nil {
		return nil, err
	}
	switch o.Action {
	case "status":
		return StudyStatus(o.Root)
	case "exam":
		return studyExam(ctx, p, o)
	case "results":
		h, err := studySession(nil, o.Root).studyLog()
		if err != nil {
			return nil, err
		}
		reg, sealed := h.last["study_registered"], h.last["study_sealed"]
		if reg == nil || sealed == nil || sealed["registration"] != reg["plan_id"] {
			return nil, errors.New("seal the study first")
		}
		var sitting Object
		if h.last["exam_started"] != nil {
			if !sameStudy(stripBackend(h.last["exam_started"]), sealed["start"]) {
				return nil, changed
			}
			var history examHistory
			for seq, r := range h.records {
				if r.kind == "run_finished" && r.data["pool"] != "exam" {
					continue
				}
				e := ledger.Record{Event: ledger.Event{Seq: seq, Kind: r.kind, Time: r.time}}
				if err := history.observe(e, r.data); err != nil {
					return nil, err
				}
			}
			exams, err := history.verified()
			if err != nil {
				return nil, err
			}
			if len(exams) != 1 || !sameStudy(h.last["study_exam_approved"]["start"], sealed["start"]) {
				return nil, changed
			}
			sitting = exams[0].(Object)
		}
		return studyResults(reg, sealed, sitting)
	case "plan", "run", "seal":
	default:
		return nil, errors.New("unknown study action")
	}
	if p == nil || o.Method == nil {
		return nil, errors.New("study requires a project")
	}
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		return nil, errors.New("INTAKE_ONLY: study requires separate authorization")
	}
	if o.Action == "plan" {
		if window.Expired(p.Project.Deadline) {
			return nil, expired
		}
		return o.proposal(p, nil)
	}
	parent := studySession(p, o.Root)
	defer parent.Close()
	_, err := os.Lstat(o.Root)
	fresh := errors.Is(err, os.ErrNotExist)
	if err != nil && !fresh {
		return nil, err
	}
	if fresh && o.Action != "run" {
		return nil, errors.New("study not registered")
	}
	var reg Object
	if !fresh {
		h, err := parent.studyLog()
		if err != nil {
			return nil, err
		}
		reg = h.last["study_registered"]
		if reg == nil {
			return nil, errors.New("study not registered")
		}
	}
	if o.Action == "run" {
		proposal, err := o.proposal(p, reg)
		if err != nil {
			return nil, err
		}
		if proposal["plan_id"] != o.Accept || !fresh && !sameStudy(reg, proposal) {
			return nil, errors.New("PLAN_CHANGED: confirm study plan")
		}
		reg = proposal
		if p.Project.RequiresTrustedNative() && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
			return nil, errors.New("set HB_TRUSTED_NATIVE=1 to allow host execution")
		}
		if len(p.Project.Station.LaunchIssues()) != 0 {
			return nil, errors.New("MODEL_ENV_REQUIRED: configure model access")
		}
		if fresh {
			if window.Expired(p.Project.Deadline) {
				return nil, expired
			}
			if err = o.stage(ctx, parent, reg, nil); err != nil {
				return nil, err
			}
		}
	}
	if err = parent.lockFiles(true, "study.lock"); err != nil {
		return nil, err
	}
	h, err := parent.studyLog()
	if err != nil {
		return nil, err
	}
	if !sameStudy(reg, h.last["study_registered"]) || reg["state"] != o.Root || !sameStudy(reg["inputs"], p.Inputs) || h.last["plan_accepted"]["plan_id"] != p.ID || len(parent.snapshot) != 64 || p.Session.Read().Reason != "" {
		return nil, changed
	}
	if err = p.Recheck(ctx); err != nil {
		return nil, err
	}
	if err = parent.verifySnapshot(); err != nil {
		return nil, err
	}
	if err = verifyTransfer(o.Root, reg); err != nil {
		return nil, err
	}
	if err = parent.settleStudy(); err != nil {
		return nil, err
	}
	if h.last["exam_started"] != nil || o.Action == "run" && h.last["study_sealed"] != nil {
		return nil, errors.New("study is closed for development")
	}
	return o.rounds(ctx, parent, reg, h)
}
