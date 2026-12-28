package exam

// Deterministic paired schedules for the universal benchmark runtime (E2).
// Nothing here knows about datasets, models, round counts or statistics
// methods: every parameter comes from the approved Spec.

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"

	"harness-builder/internal/identity"
)

// ScheduleAlgorithm names the shuffle and rotation rules implemented by
// BuildSchedule. It is mixed into every shuffle seed so a future algorithm
// cannot silently reproduce (or collide with) an approved schedule.
const ScheduleAlgorithm = "hb-sha256-fisher-yates-rotation-v1"

var (
	ErrInsufficientCapacity = errors.New("insufficient parallel capacity")
	ErrInfraPaused          = errors.New("dispatch paused by start-skew breach")
	ErrProtocolFailed       = errors.New("evaluation protocol failed")
	ErrScheduleInvalid      = errors.New("invalid schedule")
)

type Protocol struct {
	Schedule               string   `json:"schedule"` // paired | independent
	Seed                   int64    `json:"seed"`
	Repeats                int      `json:"repeats"`
	ParallelRuns           int      `json:"parallel_runs"`
	MaxStartSkewMS         int64    `json:"max_start_skew_ms"`
	StopSkewMS             int64    `json:"stop_skew_ms"`
	MaxSkewBreachesPerPool int      `json:"max_skew_breaches_per_pool"`
	RoundBarrier           bool     `json:"round_barrier"`
	InvalidReruns          int      `json:"invalid_reruns"`
	Metric                 string   `json:"metric"`    // first_attempt_success | first_attempt_score
	Direction              string   `json:"direction"` // higher | lower ("" means higher)
	PassAt                 *float64 `json:"pass_at,omitempty"`
	Failure                float64  `json:"failure"`
}

type ComparisonSpec struct {
	ID   string   `json:"id"`
	Pool string   `json:"pool"`
	Arms []string `json:"arms"`
}

type Spec struct {
	EvaluationID string            `json:"evaluation_id"`
	Protocol     Protocol          `json:"protocol"`
	Comparisons  []ComparisonSpec  `json:"comparisons"`
	Tasks        []string          `json:"tasks"`
	TaskGroups   map[string]string `json:"task_groups,omitempty"`
}

// Block is one (comparison, repeat, task) launch unit. In a paired schedule
// it holds every arm of the comparison in launch order; in an independent
// schedule each arm gets its own single-slot block. Position orders blocks
// within a pool, starting at 0.
type Block struct {
	ID          string   `json:"id"`
	Pool        string   `json:"pool"`
	Comparison  string   `json:"comparison"`
	Task        string   `json:"task"`
	Repeat      int      `json:"repeat"`
	Position    int      `json:"position"`
	OrderedArms []string `json:"ordered_arms"`
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrScheduleInvalid, fmt.Sprintf(format, args...))
}

func (p Protocol) paired() bool { return p.Schedule == "paired" }

func (p Protocol) lowerIsBetter() bool { return p.Direction == "lower" }

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

func validateSpec(spec Spec) error {
	p := spec.Protocol
	switch {
	case spec.EvaluationID == "":
		return invalidf("evaluation id is required")
	case p.Schedule != "paired" && p.Schedule != "independent":
		return invalidf("schedule must be paired or independent, got %q", p.Schedule)
	case p.Repeats < 1:
		return invalidf("repeats must be at least 1")
	case p.ParallelRuns < 1:
		return invalidf("parallel_runs must be at least 1")
	case p.InvalidReruns < 0:
		return invalidf("invalid_reruns must not be negative")
	case p.Metric != "first_attempt_success" && p.Metric != "first_attempt_score":
		return invalidf("unsupported metric %q", p.Metric)
	case p.Direction != "" && p.Direction != "higher" && p.Direction != "lower":
		return invalidf("direction must be higher or lower, got %q", p.Direction)
	case p.Metric == "first_attempt_success" && p.PassAt == nil:
		return invalidf("first_attempt_success requires pass_at")
	case p.PassAt != nil && !finite(*p.PassAt), !finite(p.Failure):
		return invalidf("non-finite pass_at or failure")
	}
	if p.paired() {
		switch {
		case p.MaxStartSkewMS <= 0:
			return invalidf("paired schedule requires max_start_skew_ms > 0")
		case p.StopSkewMS < p.MaxStartSkewMS:
			return invalidf("stop_skew_ms must be at least max_start_skew_ms")
		case p.MaxSkewBreachesPerPool < 0:
			return invalidf("max_skew_breaches_per_pool must not be negative")
		}
	}
	if len(spec.Tasks) == 0 {
		return invalidf("no tasks")
	}
	tasks := map[string]bool{}
	for _, t := range spec.Tasks {
		if t == "" || tasks[t] {
			return invalidf("empty or duplicate task %q", t)
		}
		tasks[t] = true
	}
	if len(spec.TaskGroups) > 0 {
		for t, g := range spec.TaskGroups {
			if !tasks[t] || g == "" {
				return invalidf("task group for unknown task %q or empty group", t)
			}
		}
		for t := range tasks {
			if _, ok := spec.TaskGroups[t]; !ok {
				return invalidf("task %q has no task group", t)
			}
		}
	}
	if len(spec.Comparisons) == 0 {
		return invalidf("no comparisons")
	}
	ids := map[string]bool{}
	for _, c := range spec.Comparisons {
		if c.ID == "" || ids[c.ID] {
			return invalidf("empty or duplicate comparison id %q", c.ID)
		}
		ids[c.ID] = true
		if c.Pool == "" {
			return invalidf("comparison %q has no pool", c.ID)
		}
		if len(c.Arms) < 2 {
			return invalidf("comparison %q needs at least two arms", c.ID)
		}
		arms := map[string]bool{}
		for _, a := range c.Arms {
			if a == "" || arms[a] {
				return invalidf("comparison %q has empty or duplicate arm %q", c.ID, a)
			}
			arms[a] = true
		}
	}
	return checkCapacity(spec)
}

// RequiredCapacity is the slot count one atomic dispatch must reserve.
func RequiredCapacity(spec Spec) int {
	if !spec.Protocol.paired() {
		return 1
	}
	width := 0
	for _, c := range spec.Comparisons {
		width = max(width, len(c.Arms))
	}
	return width
}

// PlannedSlots is the sum over comparisons of tasks × repeats × width.
func PlannedSlots(spec Spec) int {
	n := 0
	for _, c := range spec.Comparisons {
		n += len(spec.Tasks) * spec.Protocol.Repeats * len(c.Arms)
	}
	return n
}

func checkCapacity(spec Spec) error {
	if need := RequiredCapacity(spec); spec.Protocol.ParallelRuns < need {
		return fmt.Errorf("%w: %s schedule needs parallel_runs >= %d, have %d",
			ErrInsufficientCapacity, spec.Protocol.Schedule, need, spec.Protocol.ParallelRuns)
	}
	return nil
}

func blockID(comparison string, repeat int, task string) string {
	return fmt.Sprintf("%s/r%d/%s", comparison, repeat, task)
}

func expectedBlockID(b Block, paired bool) string {
	id := blockID(b.Comparison, b.Repeat, b.Task)
	if !paired && len(b.OrderedArms) == 1 {
		id += "/" + b.OrderedArms[0]
	}
	return id
}

// BuildSchedule deterministically lays out every block of the evaluation.
// Per (pool, repeat) the (comparison, task) units are sorted by a stable key,
// shuffled with a seed derived from (algorithm, seed, pool, repeat), and then
// each comparison's arms are cyclically rotated in shuffled order so every
// launch position is balanced to within one per round. Comparisons that share
// an arm still get their own blocks and slots. The result is sorted by
// (pool, position).
func BuildSchedule(spec Spec) ([]Block, error) {
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	paired := spec.Protocol.paired()
	byPool := map[string][]ComparisonSpec{}
	for _, c := range spec.Comparisons {
		byPool[c.Pool] = append(byPool[c.Pool], c)
	}
	pools := sortedKeys(byPool)
	type unit struct {
		comp ComparisonSpec
		task string
	}
	var out []Block
	for _, pool := range pools {
		comps := slices.Clone(byPool[pool])
		slices.SortFunc(comps, func(a, b ComparisonSpec) int { return cmp.Compare(a.ID, b.ID) })
		tasks := slices.Sorted(slices.Values(spec.Tasks))
		position := 0
		for r := 1; r <= spec.Protocol.Repeats; r++ {
			units := make([]unit, 0, len(comps)*len(tasks))
			for _, c := range comps {
				for _, t := range tasks {
					units = append(units, unit{c, t})
				}
			}
			rng, err := newShuffleStream(spec.Protocol.Seed, pool, r)
			if err != nil {
				return nil, err
			}
			for i := len(units) - 1; i > 0; i-- {
				j := rng.uniform(uint64(i + 1))
				units[i], units[j] = units[j], units[i]
			}
			seen := map[string]int{}
			for _, u := range units {
				k := len(u.comp.Arms)
				offset := (seen[u.comp.ID] + r - 1) % k
				seen[u.comp.ID]++
				arms := append(slices.Clone(u.comp.Arms[offset:]), u.comp.Arms[:offset]...)
				base := Block{Pool: pool, Comparison: u.comp.ID, Task: u.task, Repeat: r}
				if paired {
					base.ID, base.Position, base.OrderedArms = blockID(u.comp.ID, r, u.task), position, arms
					out = append(out, base)
					position++
					continue
				}
				for _, arm := range arms {
					b := base
					b.OrderedArms = []string{arm}
					b.ID, b.Position = expectedBlockID(b, false), position
					out = append(out, b)
					position++
				}
			}
		}
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// shuffleStream is a counter-mode SHA-256 generator, fully specified so
// offline tools in any language can reproduce a schedule bit for bit.
type shuffleStream struct {
	key     [32]byte
	counter uint64
}

func newShuffleStream(seed int64, pool string, repeat int) (*shuffleStream, error) {
	material, err := identity.Canonical([]any{ScheduleAlgorithm, seed, pool, repeat})
	if err != nil {
		return nil, err
	}
	return &shuffleStream{key: sha256.Sum256(material)}, nil
}

func (s *shuffleStream) next() uint64 {
	var buf [40]byte
	copy(buf[:32], s.key[:])
	binary.BigEndian.PutUint64(buf[32:], s.counter)
	s.counter++
	sum := sha256.Sum256(buf[:])
	return binary.BigEndian.Uint64(sum[:8])
}

// uniform returns an unbiased value in [0, n) by rejection sampling.
func (s *shuffleStream) uniform(n uint64) int {
	threshold := -n % n
	for {
		if x := s.next(); x >= threshold {
			return int(x % n)
		}
	}
}

// CanonicalSchedule is the byte form shown in previews, digested for
// approval and persisted for recovery.
func CanonicalSchedule(blocks []Block) ([]byte, error) {
	items := make([]any, len(blocks))
	for i, b := range blocks {
		items[i] = map[string]any{
			"id": b.ID, "pool": b.Pool, "comparison": b.Comparison, "task": b.Task,
			"repeat": b.Repeat, "position": b.Position, "ordered_arms": slices.Clone(b.OrderedArms),
		}
	}
	return identity.Canonical(items)
}

func ScheduleDigest(blocks []Block) (string, error) {
	raw, err := CanonicalSchedule(blocks)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

type slotKey struct {
	comparison, task string
	repeat           int
	arm              string
}

// ValidateSchedule checks a generated or imported schedule against the spec:
// coverage, uniqueness, block ids, arm membership and width, capacity, round
// order within each pool, contiguous positions and balanced launch order.
func ValidateSchedule(spec Spec, blocks []Block) error {
	if err := validateSpec(spec); err != nil {
		return err
	}
	paired := spec.Protocol.paired()
	comps := map[string]ComparisonSpec{}
	for _, c := range spec.Comparisons {
		comps[c.ID] = c
	}
	tasks := map[string]bool{}
	for _, t := range spec.Tasks {
		tasks[t] = true
	}
	slots := map[slotKey]bool{}
	ids := map[string]bool{}
	byPool := map[string][]Block{}
	positions := map[string]map[int]bool{}
	for _, b := range blocks {
		c, ok := comps[b.Comparison]
		switch {
		case b.ID == "" || b.Task == "" || b.Pool == "":
			return invalidf("block with empty id, task or pool")
		case !ok:
			return invalidf("block %q references unknown comparison %q", b.ID, b.Comparison)
		case b.Pool != c.Pool:
			return invalidf("block %q is in pool %q, comparison %q uses %q", b.ID, b.Pool, c.ID, c.Pool)
		case !tasks[b.Task]:
			return invalidf("block %q references unknown task %q", b.ID, b.Task)
		case b.Repeat < 1 || b.Repeat > spec.Protocol.Repeats:
			return invalidf("block %q has repeat %d outside 1..%d", b.ID, b.Repeat, spec.Protocol.Repeats)
		case b.Position < 0:
			return invalidf("block %q has negative position", b.ID)
		}
		if paired {
			if len(b.OrderedArms) != len(c.Arms) || !sameSet(b.OrderedArms, c.Arms) {
				return invalidf("block %q arms %v are not a permutation of %v", b.ID, b.OrderedArms, c.Arms)
			}
		} else if len(b.OrderedArms) != 1 || !slices.Contains(c.Arms, b.OrderedArms[0]) {
			return invalidf("independent block %q must hold exactly one arm of %v", b.ID, c.Arms)
		}
		if len(b.OrderedArms) > spec.Protocol.ParallelRuns {
			return fmt.Errorf("%w: block %q needs %d slots, parallel_runs is %d",
				ErrInsufficientCapacity, b.ID, len(b.OrderedArms), spec.Protocol.ParallelRuns)
		}
		if b.ID != expectedBlockID(b, paired) {
			return invalidf("block id %q does not match its position key (want %q)", b.ID, expectedBlockID(b, paired))
		}
		if ids[b.ID] {
			return invalidf("duplicate block id %q", b.ID)
		}
		ids[b.ID] = true
		if positions[b.Pool] == nil {
			positions[b.Pool] = map[int]bool{}
		}
		if positions[b.Pool][b.Position] {
			return invalidf("duplicate position %d in pool %q", b.Position, b.Pool)
		}
		positions[b.Pool][b.Position] = true
		for _, arm := range b.OrderedArms {
			k := slotKey{b.Comparison, b.Task, b.Repeat, arm}
			if slots[k] {
				return invalidf("slot %v scheduled twice", k)
			}
			slots[k] = true
		}
		byPool[b.Pool] = append(byPool[b.Pool], b)
	}
	if want := PlannedSlots(spec); len(slots) != want {
		return invalidf("schedule covers %d slots, spec plans %d", len(slots), want)
	}
	for pool, pb := range byPool {
		ordered := slices.Clone(pb)
		slices.SortFunc(ordered, func(a, b Block) int { return cmp.Compare(a.Position, b.Position) })
		for i, b := range ordered {
			if b.Position != i {
				return invalidf("pool %q positions are not contiguous from 0", pool)
			}
			if i > 0 && b.Repeat < ordered[i-1].Repeat {
				return invalidf("pool %q runs repeat %d after repeat %d", pool, b.Repeat, ordered[i-1].Repeat)
			}
		}
	}
	if paired {
		return checkBalance(spec, blocks)
	}
	return nil
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// checkBalance requires, per (comparison, repeat) and launch position, that
// arm counts differ by at most one.
func checkBalance(spec Spec, blocks []Block) error {
	type round struct {
		comparison string
		repeat     int
	}
	counts := map[round][]map[string]int{}
	for _, b := range blocks {
		k := round{b.Comparison, b.Repeat}
		if counts[k] == nil {
			counts[k] = make([]map[string]int, len(b.OrderedArms))
			for i := range counts[k] {
				counts[k][i] = map[string]int{}
			}
		}
		for i, arm := range b.OrderedArms {
			counts[k][i][arm]++
		}
	}
	for _, c := range spec.Comparisons {
		for r := 1; r <= spec.Protocol.Repeats; r++ {
			for launch, byArm := range counts[round{c.ID, r}] {
				lo, hi := math.MaxInt, 0
				for _, arm := range c.Arms {
					lo, hi = min(lo, byArm[arm]), max(hi, byArm[arm])
				}
				if hi-lo > 1 {
					return invalidf("comparison %q repeat %d launch position %d is unbalanced (%d vs %d)", c.ID, r, launch, lo, hi)
				}
			}
		}
	}
	return nil
}

var scheduleCSVHeader = []string{"id", "pool", "comparison", "task", "repeat", "position", "launch", "arm"}

// FormatSchedule renders blocks as canonical JSON or as CSV with one row per
// slot (launch is the 0-based index within the block).
func FormatSchedule(blocks []Block, format string) ([]byte, error) {
	switch format {
	case "json":
		return CanonicalSchedule(blocks)
	case "csv":
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		if err := w.Write(scheduleCSVHeader); err != nil {
			return nil, err
		}
		for _, b := range blocks {
			for launch, arm := range b.OrderedArms {
				row := []string{b.ID, b.Pool, b.Comparison, b.Task, strconv.Itoa(b.Repeat),
					strconv.Itoa(b.Position), strconv.Itoa(launch), arm}
				if err := w.Write(row); err != nil {
					return nil, err
				}
			}
		}
		w.Flush()
		return buf.Bytes(), w.Error()
	}
	return nil, invalidf("unsupported schedule format %q", format)
}

// ImportSchedule parses a frozen JSON or CSV schedule and validates it with
// exactly the same checks as a generated one.
func ImportSchedule(spec Spec, raw []byte, format string) ([]Block, error) {
	var blocks []Block
	var err error
	switch format {
	case "json":
		blocks, err = parseScheduleJSON(raw)
	case "csv":
		blocks, err = parseScheduleCSV(raw)
	default:
		return nil, invalidf("unsupported schedule format %q", format)
	}
	if err != nil {
		return nil, err
	}
	if err := ValidateSchedule(spec, blocks); err != nil {
		return nil, err
	}
	return blocks, nil
}

func parseScheduleJSON(raw []byte) ([]Block, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var blocks []Block
	if err := d.Decode(&blocks); err != nil {
		return nil, invalidf("schedule json: %v", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalidf("schedule json: trailing data")
	}
	return blocks, nil
}

func parseScheduleCSV(raw []byte) ([]Block, error) {
	r := csv.NewReader(bytes.NewReader(raw))
	r.FieldsPerRecord = len(scheduleCSVHeader)
	records, err := r.ReadAll()
	if err != nil {
		return nil, invalidf("schedule csv: %v", err)
	}
	if len(records) == 0 || !slices.Equal(records[0], scheduleCSVHeader) {
		return nil, invalidf("schedule csv: header must be %v", scheduleCSVHeader)
	}
	var blocks []Block
	index := map[string]int{}
	launches := map[string]map[int]string{}
	for line, rec := range records[1:] {
		repeat, err1 := strconv.Atoi(rec[4])
		position, err2 := strconv.Atoi(rec[5])
		launch, err3 := strconv.Atoi(rec[6])
		if err := errors.Join(err1, err2, err3); err != nil || launch < 0 {
			return nil, invalidf("schedule csv line %d: bad integer", line+2)
		}
		b := Block{ID: rec[0], Pool: rec[1], Comparison: rec[2], Task: rec[3], Repeat: repeat, Position: position}
		i, seen := index[b.ID]
		if !seen {
			i = len(blocks)
			index[b.ID] = i
			blocks = append(blocks, b)
			launches[b.ID] = map[int]string{}
		} else if prev := blocks[i]; prev.Pool != b.Pool || prev.Comparison != b.Comparison ||
			prev.Task != b.Task || prev.Repeat != b.Repeat || prev.Position != b.Position {
			return nil, invalidf("schedule csv line %d: block %q fields disagree", line+2, b.ID)
		}
		if _, dup := launches[b.ID][launch]; dup {
			return nil, invalidf("schedule csv line %d: duplicate launch %d", line+2, launch)
		}
		launches[b.ID][launch] = rec[7]
	}
	for i := range blocks {
		l := launches[blocks[i].ID]
		for k := 0; k < len(l); k++ {
			arm, ok := l[k]
			if !ok {
				return nil, invalidf("block %q launch positions are not contiguous", blocks[i].ID)
			}
			blocks[i].OrderedArms = append(blocks[i].OrderedArms, arm)
		}
	}
	return blocks, nil
}
