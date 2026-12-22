package examserver

import (
	"fmt"
	"regexp"
	"slices"

	"harness-builder/internal/examproto"
)

// Purposes a start request may declare. A regular exam examines one
// delivered version against the initial version (and, when the frozen
// settings ask for it, the delivered version without model access). A study
// exam is the sealed common exam of a paired study: the initial version and
// every round's passed delivery, never a no-model control.
const (
	PurposeExam      = "exam"
	PurposeStudyExam = "study_exam"
	withoutModelName = "delivered-without-model"
)

var (
	sittingIDPattern = regexp.MustCompile(`^x[0-9]{4}$`)
	versionPattern   = regexp.MustCompile(`^v[0-9]+$`)
	hexHashPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	objectNamePat    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	startKeys        = []string{"exam", "limits", "objects", "scenario_hash", "settings", "solver_model", "solver_settings", "tasks"}
)

func changedf(format string, args ...any) error {
	return examproto.Errorf(examproto.CodeExamChanged, format, args...)
}

// validateStart checks a start request against the complete approved frozen
// pack: scope (every and only the frozen holdout aliases), grading settings
// (repeats, uses, aggregate, failure score, invalid reruns, no-model
// control), per-run limits, solver model and settings, the initial version,
// the compared objects and the binding of the development plan. Checking
// aliases one by one is not enough: a request could drop tasks, repeat them,
// change repeats or add objects and still name only known aliases.
func validateStart(meta PackMeta, req examproto.StartRequest) (string, error) {
	purpose, _ := req.Plan["purpose"].(string)
	if purpose != PurposeExam && purpose != PurposeStudyExam {
		return "", changedf("start request must declare purpose %q or %q", PurposeExam, PurposeStudyExam)
	}
	if b, _ := req.Plan["binding"].(string); b == "" || b != meta.Binding {
		return "", changedf("development plan binding differs from the frozen pack")
	}
	if p, _ := req.Plan["pack"].(string); p != meta.ID {
		return "", changedf("start request names a different pack")
	}
	start := req.Start
	keys := make([]string, 0, len(start))
	for k := range start {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, startKeys) {
		return "", changedf("start fields differ from the approved exam shape")
	}
	if id, _ := start["exam"].(string); !sittingIDPattern.MatchString(id) {
		return "", changedf("invalid exam sitting id")
	}
	if start["scenario_hash"] != meta.ScenarioHash {
		return "", changedf("scenario hash mismatch")
	}
	if err := sameTaskSet(meta.Aliases, start["tasks"]); err != nil {
		return "", err
	}
	if !sameCanon(start["settings"], meta.Settings) {
		return "", changedf("exam settings (repeats, uses, aggregate, failure score, reruns or no-model control) differ from the frozen pack")
	}
	limits, _ := start["limits"].(map[string]any)
	if limits == nil {
		return "", changedf("missing exam limits")
	}
	for k, want := range meta.Limits {
		if !sameCanon(limits[k], want) {
			return "", changedf("exam limit %s differs from the frozen pack", k)
		}
	}
	if m, _ := start["solver_model"].(string); m != meta.SolverModel {
		return "", changedf("solver model differs from the frozen pack")
	}
	if !sameCanon(start["solver_settings"], meta.SolverSetting) {
		return "", changedf("solver settings differ from the frozen pack")
	}
	withoutModel, _ := meta.Settings["without_model"].(bool)
	if err := checkObjects(meta, purpose, withoutModel, start["objects"]); err != nil {
		return "", err
	}
	return purpose, nil
}

func sameTaskSet(frozen []string, raw any) error {
	list, _ := raw.([]any)
	got := make([]string, 0, len(list))
	for _, item := range list {
		alias, ok := item.(string)
		if !ok {
			return changedf("invalid exam task alias")
		}
		got = append(got, alias)
	}
	if len(got) == 0 {
		return changedf("missing exam tasks")
	}
	sorted := slices.Clone(got)
	slices.Sort(sorted)
	if len(slices.Compact(slices.Clone(sorted))) != len(sorted) {
		return changedf("duplicate exam task alias")
	}
	want := slices.Clone(frozen)
	slices.Sort(want)
	if !slices.Equal(sorted, want) {
		return changedf("exam tasks must be exactly the %d frozen holdout tasks", len(want))
	}
	return nil
}

type startObject struct {
	name, version, hash string
	noModel             bool
}

func checkObjects(meta PackMeta, purpose string, withoutModel bool, raw any) error {
	list, _ := raw.([]any)
	if len(list) == 0 {
		return changedf("missing exam objects")
	}
	objs := map[string]startObject{}
	var order []string
	for _, item := range list {
		obj, _ := item.(map[string]any)
		name, _ := obj["name"].(string)
		version, _ := obj["version"].(string)
		hash, _ := obj["hash"].(string)
		model, hasModel := obj["model"]
		allowed := 3
		if hasModel {
			allowed = 4
		}
		if len(obj) != allowed || !objectNamePat.MatchString(name) || !versionPattern.MatchString(version) || !hexHashPattern.MatchString(hash) {
			return examproto.Errorf(examproto.CodeObjectMismatch, "invalid exam object %q", name)
		}
		if hasModel && model != false {
			return changedf("object %s: model may only be false", name)
		}
		if _, dup := objs[name]; dup {
			return changedf("duplicate exam object %s", name)
		}
		objs[name] = startObject{name: name, version: version, hash: hash, noModel: hasModel}
		order = append(order, name)
	}
	base, ok := objs["baseline"]
	if !ok || base.version != "v0" || base.hash != meta.InitialHash || base.noModel {
		return changedf("the baseline object must be the frozen initial version")
	}
	switch purpose {
	case PurposeExam:
		want := []string{"baseline", "delivered"}
		if withoutModel {
			want = append(want, withoutModelName)
		}
		got := slices.Clone(order)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			return changedf("a regular exam compares exactly %v; got %v", want, order)
		}
		d := objs["delivered"]
		if d.noModel || d.version == "v0" {
			return changedf("the delivered object must be a delivered version with model access")
		}
		if withoutModel {
			w := objs[withoutModelName]
			if !w.noModel || w.version != d.version || w.hash != d.hash {
				return changedf("the no-model control must be the delivered version without model access")
			}
		}
	case PurposeStudyExam:
		if len(objs) < 2 {
			return changedf("a study exam needs at least one delivered round")
		}
		for _, o := range objs {
			if o.noModel || o.name == withoutModelName || o.name == "delivered" {
				return changedf("a study exam compares the baseline and round deliveries only (%s)", o.name)
			}
		}
	default:
		return changedf("unknown purpose %s", purpose)
	}
	return nil
}

// deliveredHash returns the delivered object's hash of a regular exam start.
func deliveredHash(start map[string]any) string {
	list, _ := start["objects"].([]any)
	for _, item := range list {
		obj, _ := item.(map[string]any)
		if obj["name"] == "delivered" {
			h, _ := obj["hash"].(string)
			return h
		}
	}
	return ""
}

// allowedUses is the smaller of the grant's uses and the frozen exam uses.
func allowedUses(g Grant, meta PackMeta) int {
	n := g.Uses
	if v, ok := meta.Settings["uses"]; ok {
		var u int
		if _, err := fmt.Sscan(fmt.Sprint(v), &u); err == nil && u > 0 && u < n {
			n = u
		}
	}
	return n
}
