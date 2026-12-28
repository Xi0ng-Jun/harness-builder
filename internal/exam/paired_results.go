package exam

// Paired statistics (E3). Only attempt 1 of each planned slot counts; later
// attempts are billed but never substituted. Unstarted slots are missing,
// never zero, and failed or invalid rows are never dropped from the
// denominator. Resampling, intervals and multiple-comparison rules belong to
// offline analyzers fed by the JSONL exports below.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

type Observation struct {
	BlockID         string    `json:"block_id"`
	Comparison      string    `json:"comparison"`
	Task            string    `json:"task"`
	Repeat          int       `json:"repeat"`
	Arm             string    `json:"arm"`
	TaskGroup       string    `json:"task_group,omitempty"`
	PairID          string    `json:"pair_id,omitempty"`
	RunUID          string    `json:"run_uid"`
	Attempt         int       `json:"attempt"`
	StartedAt       time.Time `json:"started_at"`
	EndedAt         time.Time `json:"ended_at"`
	StartOrder      int       `json:"start_order"`      // 1-based actual launch order within the block
	ExecutionStatus string    `json:"execution_status"` // "not_started" marks an unlaunched slot
	Validity        string    `json:"validity"`         // valid | invalid
	GradeStatus     string    `json:"grade_status"`     // scored | no_score | unavailable
	RawScore        *float64  `json:"raw_score"`
	InfraOK         bool      `json:"infra_ok"`
	Reason          string    `json:"reason,omitempty"`
	Requests        int64     `json:"requests"`
	TokensIn        int64     `json:"tokens_in"`
	TokensOut       int64     `json:"tokens_out"`
	Seconds         float64   `json:"seconds"`
	StartSkewMS     int64     `json:"start_skew_ms"`
}

// RunStatus carries dispatcher-level protocol outcomes into the report.
type RunStatus struct {
	ProtocolFailed bool     `json:"protocol_failed"`
	Reasons        []string `json:"reasons,omitempty"`
}

type Distribution struct {
	Count  int     `json:"count"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Mean   float64 `json:"mean"`
	Median float64 `json:"median"`
}

type ArmReport struct {
	Arm               string         `json:"arm"`
	Planned           int            `json:"planned"`
	Started           int            `json:"started"`
	Scorable          int            `json:"scorable"`
	Missing           int            `json:"missing"`
	Invalid           int            `json:"invalid"`
	InvalidReasons    map[string]int `json:"invalid_reasons"`
	InfraErrors       int            `json:"infra_errors"`
	GradeUnavailable  int            `json:"grade_unavailable"`
	UnscorableReasons map[string]int `json:"unscorable_reasons"`
	Passes            int            `json:"passes"`
	FirstAttemptRate  *float64       `json:"first_attempt_rate"` // passes / scorable, success metric only
	MeanScore         *float64       `json:"mean_score"`         // original units, score metric only
	Requests          int64          `json:"requests"`
	TokensIn          int64          `json:"tokens_in"`
	TokensOut         int64          `json:"tokens_out"`
	Seconds           float64        `json:"seconds"`
	Duration          Distribution   `json:"duration"`
}

type ContrastReport struct {
	Baseline                   string   `json:"baseline"`
	Arm                        string   `json:"arm"`
	PlannedPairs               int      `json:"planned_pairs"`
	ScorablePairs              int      `json:"scorable_pairs"`
	Wins                       int      `json:"wins"`
	Losses                     int      `json:"losses"`
	Ties                       int      `json:"ties"`
	NetImprovement             *float64 `json:"net_improvement"`     // (wins-losses)/planned_pairs
	MeanDelta                  *float64 `json:"mean_delta"`          // improvement direction, scorable pairs
	MeanDeltaOriginal          *float64 `json:"mean_delta_original"` // arm - baseline in original units
	StartOrderReversals        int      `json:"start_order_reversals"`
	ConfirmatoryAllowed        bool     `json:"confirmatory_allowed"`
	ConfirmatoryBlockedReasons []string `json:"confirmatory_blocked_reasons"`
}

type ComparisonReport struct {
	ID                         string           `json:"id"`
	Pool                       string           `json:"pool"`
	Paired                     bool             `json:"paired"`
	Arms                       []ArmReport      `json:"arms"`
	Contrasts                  []ContrastReport `json:"contrasts"`
	StartSkewMS                Distribution     `json:"start_skew_ms"`
	StartOrderReversals        int              `json:"start_order_reversals"`
	ConfirmatoryAllowed        bool             `json:"confirmatory_allowed"`
	ConfirmatoryBlockedReasons []string         `json:"confirmatory_blocked_reasons"`
}

type Report struct {
	EvaluationID               string             `json:"evaluation_id"`
	Schedule                   string             `json:"schedule"`
	ScheduleDigest             string             `json:"schedule_digest"`
	Metric                     string             `json:"metric"`
	Direction                  string             `json:"direction"`
	PassAt                     *float64           `json:"pass_at,omitempty"`
	Failure                    float64            `json:"failure"`
	PlannedSlots               int                `json:"planned_slots"`
	ProtocolFailed             bool               `json:"protocol_failed"`
	ProtocolReasons            []string           `json:"protocol_reasons"`
	Comparisons                []ComparisonReport `json:"comparisons"`
	ConfirmatoryAllowed        bool               `json:"confirmatory_allowed"`
	ConfirmatoryBlockedReasons []string           `json:"confirmatory_blocked_reasons"`
}

// Slot outcomes. scored, invalid and no_score are classifiable (scorable).
const (
	outcomeMissing     = "missing"
	outcomeInfra       = "infra_error"
	outcomeUnavailable = "grade_unavailable"
	outcomeScored      = "scored"
	outcomeInvalid     = "invalid"
	outcomeNoScore     = "no_score"
)

func scorable(kind string) bool {
	return kind == outcomeScored || kind == outcomeInvalid || kind == outcomeNoScore
}

// classify maps one observation to its outcome and primary metric value.
func classify(p Protocol, o *Observation) (string, float64) {
	switch {
	case o.ExecutionStatus == "not_started":
		return outcomeMissing, 0
	case !o.InfraOK:
		return outcomeInfra, 0
	case o.GradeStatus == "unavailable":
		return outcomeUnavailable, 0
	}
	kind := outcomeScored
	if o.Validity == "invalid" {
		kind = outcomeInvalid
	} else if o.GradeStatus == "no_score" {
		kind = outcomeNoScore
	}
	if p.Metric == "first_attempt_success" {
		if kind != outcomeScored {
			return kind, 0
		}
		raw, pass := *o.RawScore, *p.PassAt
		if (p.lowerIsBetter() && raw <= pass) || (!p.lowerIsBetter() && raw >= pass) {
			return kind, 1
		}
		return kind, 0
	}
	if kind != outcomeScored {
		return kind, p.Failure
	}
	return kind, *o.RawScore
}

type attemptKey struct {
	block, arm string
	attempt    int
}

type prepared struct {
	spec   Spec
	blocks map[string]Block
	byPos  map[slotKey]Block
	first  map[slotKey]*Observation
	rows   []Observation
}

// prepare validates the schedule and every row against it.
func prepare(spec Spec, blocks []Block, rows []Observation) (*prepared, error) {
	if err := ValidateSchedule(spec, blocks); err != nil {
		return nil, err
	}
	p := &prepared{spec: spec, blocks: map[string]Block{}, byPos: map[slotKey]Block{}, first: map[slotKey]*Observation{}}
	for _, b := range blocks {
		p.blocks[b.ID] = b
		for _, arm := range b.OrderedArms {
			p.byPos[slotKey{b.Comparison, b.Task, b.Repeat, arm}] = b
		}
	}
	p.rows = slices.Clone(rows)
	seen := map[attemptKey]bool{}
	for i := range p.rows {
		o := &p.rows[i]
		if err := checkRow(spec, p.blocks, o); err != nil {
			return nil, fmt.Errorf("%w: observation %d (%s/%s attempt %d): %v", ErrScheduleInvalid, i, o.BlockID, o.Arm, o.Attempt, err)
		}
		k := attemptKey{o.BlockID, o.Arm, o.Attempt}
		if seen[k] {
			return nil, fmt.Errorf("%w: duplicate observation %s/%s attempt %d", ErrScheduleInvalid, o.BlockID, o.Arm, o.Attempt)
		}
		seen[k] = true
		if o.Attempt == 1 {
			p.first[slotKey{o.Comparison, o.Task, o.Repeat, o.Arm}] = o
		}
	}
	for k := range seen {
		if !seen[attemptKey{k.block, k.arm, 1}] {
			return nil, fmt.Errorf("%w: %s/%s has attempt %d without attempt 1", ErrScheduleInvalid, k.block, k.arm, k.attempt)
		}
	}
	return p, nil
}

func checkRow(spec Spec, blocks map[string]Block, o *Observation) error {
	b, ok := blocks[o.BlockID]
	switch {
	case !ok:
		return fmt.Errorf("unknown block")
	case o.Comparison != b.Comparison || o.Task != b.Task || o.Repeat != b.Repeat:
		return fmt.Errorf("position key disagrees with block %s", b.ID)
	case !slices.Contains(b.OrderedArms, o.Arm):
		return fmt.Errorf("arm not in block")
	case o.Attempt < 1:
		return fmt.Errorf("attempt must be at least 1")
	case len(spec.TaskGroups) > 0 && o.TaskGroup != "" && o.TaskGroup != spec.TaskGroups[o.Task]:
		return fmt.Errorf("task group %q disagrees with spec", o.TaskGroup)
	case o.RawScore != nil && !finite(*o.RawScore):
		return fmt.Errorf("non-finite raw score")
	case o.ExecutionStatus == "not_started" || !o.InfraOK:
		if !slices.Contains([]string{"", "valid", "invalid"}, o.Validity) ||
			!slices.Contains([]string{"", "scored", "no_score", "unavailable"}, o.GradeStatus) {
			return fmt.Errorf("unknown validity or grade status")
		}
		return nil
	case o.Validity != "valid" && o.Validity != "invalid":
		return fmt.Errorf("validity must be valid or invalid, got %q", o.Validity)
	case o.GradeStatus != "scored" && o.GradeStatus != "no_score" && o.GradeStatus != "unavailable":
		return fmt.Errorf("grade status must be scored, no_score or unavailable, got %q", o.GradeStatus)
	case o.GradeStatus == "scored" && o.RawScore == nil:
		return fmt.Errorf("scored observation without raw score")
	}
	return nil
}

func (p *prepared) outcome(k slotKey) (string, float64, *Observation) {
	o := p.first[k]
	if o == nil {
		return outcomeMissing, 0, nil
	}
	kind, v := classify(p.spec.Protocol, o)
	return kind, v, o
}

// Summarize reports every pre-registered comparison. See SummarizeRun.
func Summarize(spec Spec, blocks []Block, rows []Observation) (Report, error) {
	return SummarizeRun(spec, blocks, rows, RunStatus{})
}

// SummarizeRun is Summarize plus the dispatcher's protocol outcome. Any
// incomplete slot, infrastructure error or protocol failure forbids a
// confirmatory conclusion; the scorable subset stays a diagnostic with its
// planned denominator.
func SummarizeRun(spec Spec, blocks []Block, rows []Observation, run RunStatus) (Report, error) {
	p, err := prepare(spec, blocks, rows)
	if err != nil {
		return Report{}, err
	}
	digest, err := ScheduleDigest(blocks)
	if err != nil {
		return Report{}, err
	}
	pr := spec.Protocol
	direction := pr.Direction
	if direction == "" {
		direction = "higher"
	}
	r := Report{
		EvaluationID: spec.EvaluationID, Schedule: pr.Schedule, ScheduleDigest: digest,
		Metric: pr.Metric, Direction: direction, PassAt: pr.PassAt, Failure: pr.Failure,
		PlannedSlots: PlannedSlots(spec), ProtocolFailed: run.ProtocolFailed,
		ProtocolReasons: slices.Clone(run.Reasons), ConfirmatoryAllowed: true,
		ConfirmatoryBlockedReasons: []string{},
	}
	for _, c := range spec.Comparisons {
		cr := p.comparison(c, run)
		if !cr.ConfirmatoryAllowed {
			r.ConfirmatoryAllowed = false
			for _, reason := range cr.ConfirmatoryBlockedReasons {
				r.ConfirmatoryBlockedReasons = append(r.ConfirmatoryBlockedReasons, c.ID+": "+reason)
			}
		}
		r.Comparisons = append(r.Comparisons, cr)
	}
	return r, nil
}

func (p *prepared) comparison(c ComparisonSpec, run RunStatus) ComparisonReport {
	paired := p.spec.Protocol.paired()
	cr := ComparisonReport{ID: c.ID, Pool: c.Pool, Paired: paired, ConfirmatoryAllowed: true, ConfirmatoryBlockedReasons: []string{}}
	for _, arm := range c.Arms {
		cr.Arms = append(cr.Arms, p.arm(c, arm))
	}
	for _, arm := range c.Arms[1:] {
		k := p.contrast(c, cr.Arms[0], arm, cr.Arms[slices.Index(c.Arms, arm)], run)
		if !k.ConfirmatoryAllowed {
			cr.ConfirmatoryAllowed = false
			for _, reason := range k.ConfirmatoryBlockedReasons {
				if !slices.Contains(cr.ConfirmatoryBlockedReasons, reason) {
					cr.ConfirmatoryBlockedReasons = append(cr.ConfirmatoryBlockedReasons, reason)
				}
			}
		}
		cr.Contrasts = append(cr.Contrasts, k)
	}
	if !paired {
		return cr
	}
	var skews []float64
	for _, r := range p.spec.Protocol.repeatsRange() {
		for _, task := range p.spec.Tasks {
			b := p.byPos[slotKey{c.ID, task, r, c.Arms[0]}]
			skew, seen := int64(0), false
			firstArm, firstOrder, ordered := "", 0, true
			for _, arm := range b.OrderedArms {
				o := p.first[slotKey{c.ID, task, r, arm}]
				if o == nil || o.ExecutionStatus == "not_started" {
					ordered = false
					continue
				}
				seen = true
				skew = max(skew, o.StartSkewMS)
				if o.StartOrder < 1 {
					ordered = false
				} else if firstOrder == 0 || o.StartOrder < firstOrder {
					firstArm, firstOrder = arm, o.StartOrder
				}
			}
			if seen {
				skews = append(skews, float64(skew))
			}
			if ordered && firstArm != b.OrderedArms[0] {
				cr.StartOrderReversals++
			}
		}
	}
	cr.StartSkewMS = distribution(skews)
	return cr
}

func (pr Protocol) repeatsRange() []int {
	out := make([]int, pr.Repeats)
	for i := range out {
		out[i] = i + 1
	}
	return out
}

func (p *prepared) arm(c ComparisonSpec, arm string) ArmReport {
	ar := ArmReport{Arm: arm, InvalidReasons: map[string]int{}, UnscorableReasons: map[string]int{}}
	var durations, values []float64
	for _, r := range p.spec.Protocol.repeatsRange() {
		for _, task := range p.spec.Tasks {
			ar.Planned++
			kind, v, o := p.outcome(slotKey{c.ID, task, r, arm})
			if kind != outcomeMissing {
				ar.Started++
				durations = append(durations, o.Seconds)
			}
			switch kind {
			case outcomeMissing:
				ar.Missing++
			case outcomeInfra:
				ar.InfraErrors++
				ar.UnscorableReasons[reasonOr(o.Reason, kind)]++
			case outcomeUnavailable:
				ar.GradeUnavailable++
				ar.UnscorableReasons[reasonOr(o.Reason, kind)]++
			case outcomeInvalid:
				ar.Invalid++
				ar.InvalidReasons[reasonOr(o.Reason, "unspecified")]++
			}
			if scorable(kind) {
				ar.Scorable++
				values = append(values, v)
				if v == 1 && p.spec.Protocol.Metric == "first_attempt_success" {
					ar.Passes++
				}
			}
		}
	}
	for i := range p.rows {
		if o := &p.rows[i]; o.Comparison == c.ID && o.Arm == arm {
			ar.Requests += o.Requests
			ar.TokensIn += o.TokensIn
			ar.TokensOut += o.TokensOut
			ar.Seconds += o.Seconds
		}
	}
	ar.Duration = distribution(durations)
	if mean := meanOf(values); mean != nil {
		if p.spec.Protocol.Metric == "first_attempt_success" {
			ar.FirstAttemptRate = mean
		} else {
			ar.MeanScore = mean
		}
	}
	return ar
}

func reasonOr(reason, fallback string) string {
	if reason == "" {
		return fallback
	}
	return reason
}

func (p *prepared) contrast(c ComparisonSpec, base ArmReport, arm string, ar ArmReport, run RunStatus) ContrastReport {
	pr := p.spec.Protocol
	k := ContrastReport{Baseline: c.Arms[0], Arm: arm, ConfirmatoryBlockedReasons: []string{}}
	var deltas, original []float64
	for _, r := range pr.repeatsRange() {
		for _, task := range p.spec.Tasks {
			k.PlannedPairs++
			bk, bv, bo := p.outcome(slotKey{c.ID, task, r, c.Arms[0]})
			ak, av, ao := p.outcome(slotKey{c.ID, task, r, arm})
			if bo != nil && ao != nil && pr.paired() && bk != outcomeMissing && ak != outcomeMissing &&
				bo.StartOrder > 0 && ao.StartOrder > 0 {
				b := p.byPos[slotKey{c.ID, task, r, arm}]
				planned := slices.Index(b.OrderedArms, arm) < slices.Index(b.OrderedArms, c.Arms[0])
				if planned != (ao.StartOrder < bo.StartOrder) {
					k.StartOrderReversals++
				}
			}
			if !scorable(bk) || !scorable(ak) {
				continue
			}
			k.ScorablePairs++
			delta := av - bv
			if pr.Metric == "first_attempt_score" && pr.lowerIsBetter() {
				delta = bv - av
			}
			deltas = append(deltas, delta)
			original = append(original, av-bv)
			switch {
			case delta > 0:
				k.Wins++
			case delta < 0:
				k.Losses++
			default:
				k.Ties++
			}
		}
	}
	if k.PlannedPairs > 0 {
		net := float64(k.Wins-k.Losses) / float64(k.PlannedPairs)
		k.NetImprovement = &net
	}
	k.MeanDelta, k.MeanDeltaOriginal = meanOf(deltas), meanOf(original)
	if run.ProtocolFailed {
		k.ConfirmatoryBlockedReasons = append(k.ConfirmatoryBlockedReasons, fmt.Sprintf("protocol failed: %v", run.Reasons))
	}
	for _, a := range []ArmReport{base, ar} {
		if a.InfraErrors > 0 {
			k.ConfirmatoryBlockedReasons = append(k.ConfirmatoryBlockedReasons,
				fmt.Sprintf("arm %s has %d infrastructure errors", a.Arm, a.InfraErrors))
		}
		if a.Scorable < a.Planned {
			k.ConfirmatoryBlockedReasons = append(k.ConfirmatoryBlockedReasons,
				fmt.Sprintf("arm %s incomplete: %d of %d planned slots classifiable", a.Arm, a.Scorable, a.Planned))
		}
	}
	k.ConfirmatoryAllowed = len(k.ConfirmatoryBlockedReasons) == 0
	return k
}

func meanOf(values []float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	sum := 0.0
	for _, v := range values {
		sum += v
	}
	m := sum / float64(len(values))
	return &m
}

func distribution(values []float64) Distribution {
	if len(values) == 0 {
		return Distribution{}
	}
	s := slices.Sorted(slices.Values(values))
	d := Distribution{Count: len(s), Min: s[0], Max: s[len(s)-1], Mean: *meanOf(s)}
	if n := len(s); n%2 == 1 {
		d.Median = s[n/2]
	} else {
		d.Median = (s[n/2-1] + s[n/2]) / 2
	}
	return d
}

func sortObservations(rows []Observation) []Observation {
	out := slices.Clone(rows)
	slices.SortStableFunc(out, func(a, b Observation) int {
		return cmp.Or(cmp.Compare(a.BlockID, b.BlockID), cmp.Compare(a.Arm, b.Arm),
			cmp.Compare(a.Attempt, b.Attempt), cmp.Compare(a.RunUID, b.RunUID))
	})
	return out
}

func writeJSONL[T any](items []T) ([]byte, error) {
	var buf bytes.Buffer
	for _, item := range items {
		line, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// FormatObservationsJSONL exports one row per observation, in a stable order,
// for offline analyzers (for example task-family cluster resampling).
func FormatObservationsJSONL(rows []Observation) ([]byte, error) {
	for _, o := range rows {
		if o.RawScore != nil && !finite(*o.RawScore) || !finite(o.Seconds) {
			return nil, fmt.Errorf("observation %s/%s has a non-finite number", o.BlockID, o.Arm)
		}
	}
	return writeJSONL(sortObservations(rows))
}

// ScoredObservation adds the locked primary-metric value to an observation.
// Counted is true only for attempt 1, the only attempt the report uses.
type ScoredObservation struct {
	Observation
	Outcome string   `json:"outcome"`
	Primary *float64 `json:"primary"`
	Counted bool     `json:"counted"`
}

// ScoredObservationsJSONL validates rows like Summarize and exports each with
// its outcome and primary metric; task groups are filled from the spec.
func ScoredObservationsJSONL(spec Spec, blocks []Block, rows []Observation) ([]byte, error) {
	p, err := prepare(spec, blocks, rows)
	if err != nil {
		return nil, err
	}
	sorted := sortObservations(p.rows)
	out := make([]ScoredObservation, len(sorted))
	for i := range sorted {
		o := sorted[i]
		if o.TaskGroup == "" && len(spec.TaskGroups) > 0 {
			o.TaskGroup = spec.TaskGroups[o.Task]
		}
		kind, v := classify(spec.Protocol, &o)
		s := ScoredObservation{Observation: o, Outcome: kind, Counted: o.Attempt == 1}
		if scorable(kind) {
			s.Primary = &v
		}
		out[i] = s
	}
	return writeJSONL(out)
}
