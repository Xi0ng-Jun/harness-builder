package exam

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
)

type Object = map[string]any
type Slot struct {
	Repeat int
	Task   string
	Object string
}
type attempt struct {
	outcome string
	score   float64
}
type config struct {
	repeats          int
	aggregate        string
	failure          float64
	reruns           int
	tasks            []string
	objects          []string
	byTask, byObject map[string]bool
}

func must(ok bool, msg string) {
	if !ok {
		panic(errors.New(msg))
	}
}
func guard(fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if err, _ = r.(error); err == nil {
				err = errors.New("invalid input")
			}
		}
	}()
	fn()
	return
}
func number(value any) float64 {
	if x, ok := value.(json.Number); ok {
		f, err := x.Float64()
		must(err == nil && !math.IsNaN(f) && !math.IsInf(f, 0), "invalid number")
		return f
	}
	rv := reflect.ValueOf(value)
	var f float64
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		f = float64(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		f = float64(rv.Uint())
	case reflect.Float32, reflect.Float64:
		f = rv.Float()
	default:
		must(false, "invalid number")
	}
	must(!math.IsNaN(f) && !math.IsInf(f, 0), "invalid number")
	return f
}
func integer(value any) int {
	f := number(value)
	must(f == math.Trunc(f) && math.Abs(f) <= 9e15, "invalid integer")
	return int(f)
}
func text(obj Object, key string) string {
	s, ok := obj[key].(string)
	must(ok && s != "", "invalid "+key)
	return s
}
func stringsOf(value any) (out []string) {
	rv := reflect.ValueOf(value)
	must(rv.Kind() == reflect.Slice, "invalid strings")
	for i := 0; i < rv.Len(); i++ {
		s, ok := rv.Index(i).Interface().(string)
		must(ok && s != "", "invalid strings")
		out = append(out, s)
	}
	return out
}
func parseStart(start Object) (c *config, err error) {
	err = guard(func() {
		must(start != nil, "missing start")
		settings, ok := start["settings"].(Object)
		must(ok && settings != nil, "invalid settings")
		c = &config{aggregate: "mean", reruns: 1}
		c.repeats = integer(settings["repeats"])
		must(c.repeats >= 1, "repeats must be a positive integer")
		if raw, ok := settings["aggregate"]; ok {
			c.aggregate, ok = raw.(string)
			must(ok && slices.Contains([]string{"mean", "median", "min", "max", "sum"}, c.aggregate), "invalid aggregate")
		}
		if raw, ok := settings["failure_score"]; ok {
			c.failure = number(raw)
		}
		if raw, ok := settings["invalid_reruns"]; ok {
			c.reruns = integer(raw)
			must(c.reruns >= 0, "invalid_reruns must be a non-negative integer")
		}
		c.tasks = stringsOf(start["tasks"])
		c.byTask, c.byObject = map[string]bool{}, map[string]bool{}
		for _, task := range c.tasks {
			must(!c.byTask[task], "duplicate exam task")
			c.byTask[task] = true
		}
		rv := reflect.ValueOf(start["objects"])
		must(rv.Kind() == reflect.Slice, "invalid objects")
		for i := 0; i < rv.Len(); i++ {
			obj, ok := rv.Index(i).Interface().(Object)
			must(ok && obj != nil, "invalid objects")
			name, ok := obj["name"].(string)
			must(ok && name != "", "invalid objects")
			must(!c.byObject[name], "duplicate exam object")
			c.byObject[name] = true
			c.objects = append(c.objects, name)
		}
		// Check dimensions before multiplying or allocating from ledger fields.
		must(len(c.tasks) > 0 && len(c.objects) > 0 && c.repeats <= 1000000/len(c.tasks)/len(c.objects), "invalid exam size")
	})
	return
}
func (c *config) slots() []Slot {
	out := make([]Slot, 0, c.repeats*len(c.tasks)*len(c.objects))
	for repeat := 1; repeat <= c.repeats; repeat++ {
		for _, task := range c.tasks {
			for _, object := range c.objects {
				out = append(out, Slot{repeat, task, object})
			}
		}
	}
	return out
}
func parseRuns(c *config, runs []Object) (done map[Slot][]attempt, err error) {
	err = guard(func() {
		done = map[Slot][]attempt{}
		for _, run := range runs {
			must(run != nil, "invalid exam run")
			repeat := integer(run["repeat"])
			task := text(run, "task")
			object := text(run, "object")
			slot := Slot{repeat, task, object}
			must(repeat >= 1 && repeat <= c.repeats && c.byTask[task] && c.byObject[object], "unknown exam slot")
			previous := done[slot]
			if raw, ok := run["attempt"]; ok && raw != nil {
				must(integer(raw) == len(previous)+1, "exam attempts out of order")
			}
			must(len(previous) == 0 || previous[len(previous)-1].outcome == "invalid", "exam attempt after completed slot")
			must(len(previous) < 1+c.reruns, "exam retry limit exceeded")
			outcome := text(run, "outcome")
			row := attempt{outcome: outcome}
			if outcome == "scored" {
				raw, ok := run["score"]
				must(ok, "missing exam score")
				row.score = number(raw)
			} else {
				must(outcome == "no_score" || outcome == "invalid", "invalid exam outcome")
			}
			done[slot] = append(previous, row)
		}
	})
	return
}
func Slots(start Object) ([]Slot, error) {
	c, err := parseStart(start)
	if err != nil {
		return nil, err
	}
	return c.slots(), nil
}
func load(start Object, runs []Object) (*config, map[Slot][]attempt, error) {
	c, err := parseStart(start)
	if err != nil {
		return nil, nil, err
	}
	done, err := parseRuns(c, runs)
	return c, done, err
}
func Results(start Object, runs []Object) (Object, error) {
	c, done, err := load(start, runs)
	if err != nil {
		return nil, err
	}
	out := Object{}
	for _, object := range c.objects {
		var counted []float64
		noScore, missing := 0, []any{}
		for repeat := 1; repeat <= c.repeats; repeat++ {
			for _, task := range c.tasks {
				slot := Slot{repeat, task, object}
				last := attempt{outcome: "missing"}
				if history := done[slot]; len(history) > 0 {
					last = history[len(history)-1]
				}
				switch last.outcome {
				case "scored":
					counted = append(counted, last.score)
				case "no_score":
					counted = append(counted, c.failure)
					noScore++
				default:
					missing = append(missing, Object{"task": slot.Task, "repeat": slot.Repeat})
				}
			}
		}
		var value any
		if len(counted) > 0 {
			switch c.aggregate {
			case "min":
				value = slices.Min(counted)
			case "max":
				value = slices.Max(counted)
			case "median":
				slices.Sort(counted)
				mid := len(counted) / 2
				value = counted[mid]
				if len(counted)%2 == 0 {
					value = (counted[mid-1] + counted[mid]) / 2
				}
			default:
				total := Sum(counted)
				if c.aggregate == "mean" {
					total /= float64(len(counted))
				}
				value = total
			}
			if f := value.(float64); math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, errors.New("non-finite exam aggregate")
			}
		}
		out[object] = Object{"aggregate": value, "counted": len(counted), "no_score": noScore, "without_valid_run": missing}
	}
	return out, nil
}

// Sum retains low-order terms across cancellation, as in the reference fsum.
func Sum(values []float64) float64 {
	var partials []float64
	for _, x := range values {
		i := 0
		for _, y := range partials {
			if math.Abs(x) < math.Abs(y) {
				x, y = y, x
			}
			hi := x + y
			if lo := y - (hi - x); lo != 0 {
				partials[i] = lo
				i++
			}
			x = hi
		}
		partials = append(partials[:i], x)
	}
	total := 0.0
	for i := len(partials) - 1; i >= 0; i-- {
		x, y := total, partials[i]
		total = x + y
		if low := y - (total - x); low != 0 {
			if i > 0 && (low > 0) == (partials[i-1] > 0) && (total+2*low)-total == 2*low {
				total += 2 * low
			}
			break
		}
	}
	return total
}
func Pending(start Object, runs []Object) ([]Slot, error) {
	c, done, err := load(start, runs)
	if err != nil {
		return nil, err
	}
	pending := []Slot{}
	for _, slot := range c.slots() {
		history := done[slot]
		if len(history) == 0 || history[len(history)-1].outcome == "invalid" && len(history) <= c.reruns {
			pending = append(pending, slot)
		}
	}
	return pending, nil
}
