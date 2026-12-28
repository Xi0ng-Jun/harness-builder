package experiment

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

var studyStatusRoundName = regexp.MustCompile(`^r[0-9]{3}$`)

type studyStatusRecord struct {
	kind string
	time string
	hash string
	data Object
}

type studyStatusLog struct {
	records []studyStatusRecord
	last    map[string]Object
}

type studyStatusExamSlot struct {
	repeat string
	task   string
	object string
}

func studyStatusRead(dir string) (*studyStatusLog, error) {
	var records []studyStatusRecord
	_, err := ledger.Read(dir, func(record ledger.Record) error {
		decoded, err := identity.Decode(record.Data)
		if err != nil {
			return err
		}
		data, ok := decoded.(Object)
		if !ok || data == nil {
			return errors.New("invalid study ledger payload")
		}
		records = append(records, studyStatusRecord{record.Kind, record.Time, record.Hash, data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	last := make(map[string]Object)
	for _, record := range records {
		last[record.kind] = record.data
	}
	return &studyStatusLog{records: records, last: last}, nil
}

func studyStatusRequire(object Object, key string) (any, error) {
	value, ok := object[key]
	if !ok {
		return nil, errors.New("incomplete study record")
	}
	return value, nil
}

func studyStatusFieldObject(object Object, key string) (Object, error) {
	value, err := studyStatusRequire(object, key)
	if err != nil {
		return nil, err
	}
	field, ok := value.(Object)
	if !ok || field == nil {
		return nil, errors.New("invalid study record")
	}
	return field, nil
}

func studyStatusOptionalObject(value any, present bool) (Object, error) {
	if !present || !studyStatusTruthy(value) {
		return Object{}, nil
	}
	object, ok := value.(Object)
	if !ok || object == nil {
		return nil, errors.New("invalid study record")
	}
	return object, nil
}

func studyStatusNumeric(value any) (*big.Rat, bool) {
	switch v := value.(type) {
	case json.Number:
		s := string(v)
		if s == "" {
			return nil, false
		}
		if !strings.ContainsAny(s, ".eE") {
			number, ok := new(big.Int).SetString(s, 10)
			if !ok {
				return nil, false
			}
			return new(big.Rat).SetInt(number), true
		}
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		r := new(big.Rat).SetFloat64(f)
		return r, r != nil
	case int:
		return new(big.Rat).SetInt(big.NewInt(int64(v))), true
	case int64:
		return new(big.Rat).SetInt(big.NewInt(v)), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, false
		}
		r := new(big.Rat).SetFloat64(v)
		return r, r != nil
	}
	return nil, false
}

func studyStatusTruthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		if number, ok := studyStatusNumeric(v); ok {
			return number.Sign() != 0
		}
		return string(v) != "" && string(v) != "0"
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0 && !math.IsNaN(v)
	case []any:
		return len(v) != 0
	case Object:
		return len(v) != 0
	default:
		return true
	}
}

func studyStatusEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if left, ok := studyStatusNumeric(a); ok {
		if right, ok := studyStatusNumeric(b); ok {
			return left.Cmp(right) == 0
		}
		return false
	}
	switch v := a.(type) {
	case bool:
		other, ok := b.(bool)
		return ok && v == other
	case string:
		other, ok := b.(string)
		return ok && v == other
	case []any:
		other, ok := b.([]any)
		if !ok || len(v) != len(other) {
			return false
		}
		for i := range v {
			if !studyStatusEqual(v[i], other[i]) {
				return false
			}
		}
		return true
	case Object:
		other, ok := b.(Object)
		if !ok || len(v) != len(other) {
			return false
		}
		for key, value := range v {
			otherValue, exists := other[key]
			if !exists || !studyStatusEqual(value, otherValue) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func studyStatusFloat(value any) (float64, error) {
	switch v := value.(type) {
	case json.Number:
		number, err := v.Float64()
		if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
			return 0, errors.New("invalid study number")
		}
		return number, nil
	case int:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, errors.New("invalid study number")
		}
		return v, nil
	default:
		return 0, errors.New("invalid study number")
	}
}

func studyStatusInt(value any) (int, error) {
	switch v := value.(type) {
	case json.Number:
		if number, err := v.Int64(); err == nil {
			return int(number), nil
		}
		number, err := v.Float64()
		if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number != math.Trunc(number) {
			return 0, errors.New("invalid study number")
		}
		return int(number), nil
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
			return 0, errors.New("invalid study number")
		}
		return int(v), nil
	default:
		return 0, errors.New("invalid study number")
	}
}

func studyStatusScalarKey(value any) (string, error) {
	if number, ok := studyStatusNumeric(value); ok {
		return "n:" + number.RatString(), nil
	}
	raw, err := identity.Canonical(value)
	if err != nil {
		return "", errors.New("invalid study record")
	}
	return "v:" + string(raw), nil
}

func studyStatusRoot(root string) (string, error) {
	clean := filepath.Clean(root)
	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("Study not registered")
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("Study not registered")
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil || real != clean {
		return "", errors.New("Study not registered")
	}
	return clean, nil
}

func studyStatusRoundLedger(root, name string) (string, bool, error) {
	path := root
	for _, part := range []string{"rounds", name, "ledger"} {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, false, nil
		}
		if err != nil {
			return "", false, errors.New("Missing or invalid round ledger")
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", false, errors.New("Missing or invalid round ledger")
		}
	}
	return path, true, nil
}

func studyStatusBusy(root string) (bool, error) {
	path := filepath.Join(root, "study.lock")
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("invalid study lock")
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true, nil
		}
		return false, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		return false, err
	}
	return false, nil
}

func studyStatusBaselineScores(records []studyStatusRecord) (Object, error) {
	var practice []any
	found := false
	for _, record := range records {
		if record.kind != "split_locked" {
			continue
		}
		split, err := studyStatusFieldObject(record.data, "split")
		if err != nil {
			return nil, errors.New("invalid split lock")
		}
		value, err := studyStatusRequire(split, "practice")
		if err != nil {
			return nil, errors.New("invalid split lock")
		}
		list, ok := value.([]any)
		if !ok {
			return nil, errors.New("invalid split lock")
		}
		practice, found = list, true
		break
	}
	if !found {
		return nil, errors.New("missing split lock")
	}
	scores := Object{}
	for _, value := range practice {
		task, ok := value.(string)
		if !ok {
			return nil, errors.New("invalid split lock")
		}
		if _, exists := scores[task]; !exists {
			scores[task] = nil
		}
	}
	recorded := map[string]Object{}
	for _, record := range records {
		if record.kind != "run_finished" || record.data["pool"] != "baseline" || record.data["area"] != "dev" {
			continue
		}
		value, err := studyStatusRequire(record.data, "run")
		if err != nil {
			return nil, err
		}
		run, ok := value.(string)
		if !ok {
			return nil, errors.New("invalid baseline run")
		}
		recorded[run] = record.data
	}
	for _, record := range records {
		if record.kind != "baseline_run" {
			continue
		}
		slot := record.data
		repeat, err := studyStatusRequire(slot, "repeat")
		if err != nil {
			return nil, err
		}
		if !studyStatusEqual(repeat, 1) {
			continue
		}
		runValue, err := studyStatusRequire(slot, "run")
		if err != nil {
			return nil, err
		}
		run, ok := runValue.(string)
		if !ok {
			return nil, errors.New("invalid baseline slot")
		}
		taskValue, err := studyStatusRequire(slot, "task")
		if err != nil {
			return nil, err
		}
		task, ok := taskValue.(string)
		if !ok {
			return nil, errors.New("invalid baseline slot")
		}
		invalidValue, err := studyStatusRequire(slot, "invalid")
		if err != nil {
			return nil, err
		}
		var score any
		invalid, _ := invalidValue.(string)
		if invalid == "valid" || invalid == "no_condition" {
			if data, exists := recorded[run]; exists {
				if recordedTask, has := data["task"]; has && studyStatusEqual(recordedTask, taskValue) {
					score = data["score"]
				}
			}
		}
		scores[task] = score
	}
	return scores, nil
}

func studyStatusRound(root string, registration Object, spec Object, name, head string, hasHead bool) (Object, error) {
	method, ok := spec["method"]
	if !ok {
		return nil, errors.New("invalid round specification")
	}
	arm := method
	if value, exists := spec["arm"]; exists {
		arm = value
	}
	var pair any
	if value, exists := spec["pair"]; exists {
		pair = value
	}
	row := Object{
		"name":     name,
		"arm":      arm,
		"pair":     pair,
		"phase":    "pending",
		"selected": nil,
		"launched": []any{},
		"delivery": nil,
		"score":    nil,
	}
	if tool, exists := spec["tool"]; exists {
		row["tool"] = tool
	}
	folder, exists, err := studyStatusRoundLedger(root, name)
	if err != nil {
		return nil, err
	}
	if !exists {
		if !hasHead {
			return row, nil
		}
		return nil, errors.New("Missing or invalid round ledger")
	}
	log, err := studyStatusRead(folder)
	if err != nil {
		return nil, err
	}
	planID, err := studyStatusRequire(registration, "plan_id")
	if err != nil {
		return nil, err
	}
	expected := Object{}
	for key, value := range spec {
		expected[key] = value
	}
	expected["registration"] = planID
	marker, ok := log.last["study_round"]
	if !ok || !studyStatusEqual(marker, expected) {
		return nil, errors.New("Round registration mismatch")
	}
	row["last_event"] = log.records[len(log.records)-1].time
	launched := []any{}
	for _, record := range log.records {
		if record.kind == "dev_session_started" {
			if value, exists := record.data["researcher"]; exists {
				launched = append(launched, value)
			}
		}
	}
	row["launched"] = launched
	if _, exists := log.last["researcher_saved"]; exists {
		if selected, ok := log.last["researcher_selected"]; ok {
			if version, exists := selected["version"]; exists {
				row["selected"] = version
			} else {
				row["selected"] = "r0"
			}
		} else {
			row["selected"] = "r0"
		}
	}
	var sessions, trials []Object
	for _, record := range log.records {
		switch record.kind {
		case "dev_session_finished":
			sessions = append(sessions, record.data)
		case "run_finished", "run_aborted":
			area, _ := record.data["area"].(string)
			pool, _ := record.data["pool"].(string)
			if area == "dev" && pool != "baseline" {
				trials = append(trials, record.data)
			}
		}
	}
	if len(sessions) > 0 || len(trials) > 0 {
		totalSeconds := 0.0
		for _, session := range sessions {
			value, err := studyStatusRequire(session, "seconds")
			if err != nil {
				return nil, errors.New("invalid development duration")
			}
			seconds, err := studyStatusFloat(value)
			if err != nil {
				return nil, errors.New("invalid development duration")
			}
			totalSeconds += seconds
		}
		row["seconds"] = math.RoundToEven(totalSeconds*1000) / 1000
		requests, inFlight := 0, 0
		all := append(append([]Object{}, sessions...), trials...)
		for _, record := range all {
			value, present := record["usage"]
			usage, err := studyStatusOptionalObject(value, present)
			if err != nil {
				return nil, err
			}
			if raw, exists := usage["requests"]; exists {
				number, err := studyStatusInt(raw)
				if err != nil {
					return nil, errors.New("invalid development usage")
				}
				requests += number
			}
			if raw, exists := usage["in_flight_at_close"]; exists {
				number, err := studyStatusInt(raw)
				if err != nil {
					return nil, errors.New("invalid development usage")
				}
				inFlight += number
			}
		}
		row["requests"] = requests
		row["in_flight_at_close"] = inFlight
		timeouts := []any{}
		noRequest := []any{}
		for _, session := range sessions {
			value, present := session["agent_result"]
			agent, err := studyStatusOptionalObject(value, present)
			if err != nil {
				return nil, err
			}
			if studyStatusTruthy(agent["timed_out"]) {
				nameValue, err := studyStatusRequire(session, "session")
				if err != nil {
					return nil, err
				}
				agentSeconds, err := studyStatusRequire(agent, "seconds")
				if err != nil {
					return nil, err
				}
				seconds, err := studyStatusRequire(session, "seconds")
				if err != nil {
					return nil, err
				}
				timeouts = append(timeouts, Object{"session": nameValue, "agent_seconds": agentSeconds, "seconds": seconds})
			}
			value, present = session["usage"]
			usage, err := studyStatusOptionalObject(value, present)
			if err != nil {
				return nil, err
			}
			if raw, exists := usage["requests"]; exists && studyStatusEqual(raw, 0) {
				if _, ok := value.(Object); !ok {
					return nil, errors.New("invalid development usage")
				}
				if !studyStatusTruthy(usage["in_flight_at_close"]) {
					nameValue, err := studyStatusRequire(session, "session")
					if err != nil {
						return nil, err
					}
					noRequest = append(noRequest, nameValue)
				}
			}
		}
		row["timeouts"] = timeouts
		row["no_request_sessions"] = noRequest
	}
	if _, hasArm := spec["arm"]; hasArm {
		if hasHead {
			scores, err := studyStatusBaselineScores(log.records)
			if err != nil {
				return nil, err
			}
			row["baseline_scores"] = scores
		} else if _, started := log.last["dev_session_started"]; started {
			scores, err := studyStatusBaselineScores(log.records)
			if err != nil {
				return nil, err
			}
			row["baseline_scores"] = scores
		}
	}
	if hasHead {
		last := log.records[len(log.records)-1]
		if last.hash != head || last.kind != "round_outcome" {
			return nil, errors.New("Finished round has changed")
		}
		outcome, ok := log.last["round_outcome"]
		if !ok {
			return nil, errors.New("Finished round has changed")
		}
		delivery, err := studyStatusRequire(outcome, "delivery")
		if err != nil {
			return nil, errors.New("invalid round outcome")
		}
		phase, version := "undelivered", any(nil)
		if studyStatusTruthy(delivery) {
			object, ok := delivery.(Object)
			if !ok || object == nil {
				return nil, errors.New("invalid round outcome")
			}
			value, err := studyStatusRequire(object, "version")
			if err != nil {
				return nil, errors.New("invalid round outcome")
			}
			phase, version = "delivered", value
		}
		row["phase"], row["delivery"] = phase, version
	} else if _, ok := log.last["delivery_designated"]; ok {
		row["phase"] = studyStatusStage(log.records)
	} else if _, ok := log.last["dev_session_started"]; ok {
		row["phase"] = studyStatusStage(log.records)
	} else if check, ok := log.last["check_finished"]; ok {
		value, err := studyStatusRequire(check, "ok")
		if err != nil {
			return nil, errors.New("invalid check record")
		}
		if studyStatusTruthy(value) && (log.last["baseline_run"] != nil || log.last["run_started"]["pool"] == "baseline") {
			row["phase"] = "baseline"
		} else {
			row["phase"] = "setup"
		}
	} else {
		row["phase"] = "setup"
	}
	return row, nil
}

func studyStatusStage(records []studyStatusRecord) string {
	for i := len(records) - 1; i >= 0; i-- {
		switch records[i].kind {
		case "delivery_designated":
			return "nominated"
		case "dev_session_started":
			return "development"
		}
	}
	return "setup"
}

// StudyStatus is a read-only snapshot of a registered study. It uses only the
// verified ledgers and never creates a directory, lock or ledger record.
func StudyStatus(root string) (Object, error) {
	root, err := studyStatusRoot(root)
	if err != nil {
		return nil, err
	}
	ledgerDir := filepath.Join(root, "ledger")
	info, err := os.Lstat(ledgerDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("Study not registered")
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("Study not registered")
	}
	log, err := studyStatusRead(ledgerDir)
	if err != nil {
		return nil, err
	}
	registration, ok := log.last["study_registered"]
	if !ok || !studyStatusTruthy(registration) {
		return nil, errors.New("Study not registered")
	}
	roundsValue, err := studyStatusRequire(registration, "rounds")
	if err != nil {
		return nil, errors.New("Invalid study registration")
	}
	roundsRaw, ok := roundsValue.([]any)
	if !ok || len(roundsRaw) == 0 {
		return nil, errors.New("Invalid study registration")
	}
	specs := make([]Object, len(roundsRaw))
	for i, raw := range roundsRaw {
		spec, ok := raw.(Object)
		if !ok || spec == nil {
			return nil, errors.New("Invalid study registration")
		}
		nameValue, err := studyStatusRequire(spec, "name")
		if err != nil {
			return nil, errors.New("Invalid study registration")
		}
		name, ok := nameValue.(string)
		if !ok || !studyStatusRoundName.MatchString(name) {
			return nil, errors.New("Invalid round name")
		}
		specs[i] = spec
	}
	heads := map[string]string{}
	for _, record := range log.records {
		if record.kind != "round_finished" {
			continue
		}
		nameValue, err := studyStatusRequire(record.data, "name")
		if err != nil {
			return nil, errors.New("Invalid round head")
		}
		name, ok := nameValue.(string)
		if !ok {
			return nil, errors.New("Invalid round head")
		}
		headValue, err := studyStatusRequire(record.data, "head")
		if err != nil {
			return nil, errors.New("Invalid round head")
		}
		head, ok := headValue.(string)
		if !ok || head == "" {
			return nil, errors.New("Invalid round head")
		}
		heads[name] = head
	}
	rows := make([]Object, 0, len(specs))
	for _, spec := range specs {
		name := spec["name"].(string)
		head, hasHead := heads[name]
		row, err := studyStatusRound(root, registration, spec, name, head, hasHead)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	busy, err := studyStatusBusy(root)
	if err != nil {
		return nil, err
	}
	finished, delivered := len(heads), 0
	roundRows := make([]any, 0, len(rows))
	for _, row := range rows {
		if studyStatusTruthy(row["delivery"]) {
			delivered++
		}
		roundRows = append(roundRows, row)
	}
	next := "run"
	if finished == len(rows) {
		next = "seal"
	}
	result := Object{
		"busy":        busy,
		"total":       len(rows),
		"finished":    finished,
		"delivered":   delivered,
		"rounds":      roundRows,
		"exam":        nil,
		"next_action": next,
	}
	if _, arm := specs[0]["arm"]; arm {
		comparisons := []any{}
		if len(rows)%2 != 0 {
			return nil, errors.New("Invalid study registration")
		}
		for i := 0; i < len(rows); i += 2 {
			first, second := rows[i], rows[i+1]
			aValue, aExists := first["baseline_scores"]
			bValue, bExists := second["baseline_scores"]
			if !aExists || aValue == nil || !bExists || bValue == nil {
				continue
			}
			a, aOK := aValue.(Object)
			b, bOK := bValue.(Object)
			if !aOK || !bOK {
				return nil, errors.New("invalid baseline scores")
			}
			missing := map[string]bool{}
			for task, value := range a {
				other, exists := b[task]
				if value == nil || !exists || other == nil {
					missing[task] = true
				}
			}
			for task, value := range b {
				other, exists := a[task]
				if value == nil || !exists || other == nil {
					missing[task] = true
				}
			}
			unavailable := []string{}
			for task, isMissing := range missing {
				if isMissing {
					unavailable = append(unavailable, task)
				}
			}
			slices.Sort(unavailable)
			different := []string{}
			for task, value := range a {
				if missing[task] {
					continue
				}
				if other, exists := b[task]; exists && !studyStatusEqual(value, other) {
					different = append(different, task)
				}
			}
			slices.Sort(different)
			comparisons = append(comparisons, Object{"pair": first["pair"], "different": different, "unavailable": unavailable})
		}
		result["baseline_comparison"] = comparisons
	}
	if sealed, ok := log.last["study_sealed"]; ok && studyStatusTruthy(sealed) {
		start, err := studyStatusFieldObject(sealed, "start")
		if err != nil {
			return nil, errors.New("Invalid study seal")
		}
		startExam, err := studyStatusRequire(start, "exam")
		if err != nil {
			return nil, errors.New("Invalid study seal")
		}
		settings, err := studyStatusFieldObject(start, "settings")
		if err != nil {
			return nil, errors.New("Invalid study seal")
		}
		limitValue, err := studyStatusRequire(settings, "invalid_reruns")
		if err != nil {
			return nil, errors.New("Invalid study seal")
		}
		limit, err := studyStatusFloat(limitValue)
		if err != nil {
			return nil, errors.New("Invalid study seal")
		}
		runsValue, err := studyStatusRequire(sealed, "runs")
		if err != nil {
			return nil, errors.New("Invalid study seal")
		}
		roundsValue, err := studyStatusRequire(sealed, "rounds")
		if err != nil {
			return nil, errors.New("Invalid study seal")
		}
		sealedRounds, ok := roundsValue.([]any)
		if !ok {
			return nil, errors.New("Invalid study seal")
		}
		var examRuns []Object
		for _, record := range log.records {
			if record.kind != "exam_run" {
				continue
			}
			examValue, err := studyStatusRequire(record.data, "exam")
			if err != nil {
				return nil, errors.New("Invalid exam run")
			}
			if studyStatusEqual(examValue, startExam) {
				examRuns = append(examRuns, record.data)
			}
		}
		finishedSlots := 0
		if start["mode"] == "benchmark" {
			blockGroups := map[string][]Object{}
			for _, run := range examRuns {
				bid := fmt.Sprint(run["block_id"])
				arm := fmt.Sprint(run["object"])
				if arm == "<nil>" || arm == "" {
					arm = fmt.Sprint(run["arm"])
				}
				key := bid + "\x00" + arm
				blockGroups[key] = append(blockGroups[key], run)
			}
			for _, group := range blockGroups {
				last := group[len(group)-1]
				outcome, err := studyStatusRequire(last, "outcome")
				if err != nil {
					return nil, errors.New("Invalid exam run")
				}
				if !studyStatusEqual(outcome, "invalid") || float64(len(group)) > limit {
					finishedSlots++
				}
			}
		} else {
			groups := map[studyStatusExamSlot][]Object{}
			for _, run := range examRuns {
				repeatValue, err := studyStatusRequire(run, "repeat")
				if err != nil {
					return nil, errors.New("Invalid exam run")
				}
				taskValue, err := studyStatusRequire(run, "task")
				if err != nil {
					return nil, errors.New("Invalid exam run")
				}
				objectValue, err := studyStatusRequire(run, "object")
				if err != nil {
					return nil, errors.New("Invalid exam run")
				}
				repeat, err := studyStatusScalarKey(repeatValue)
				if err != nil {
					return nil, err
				}
				task, err := studyStatusScalarKey(taskValue)
				if err != nil {
					return nil, err
				}
				object, err := studyStatusScalarKey(objectValue)
				if err != nil {
					return nil, err
				}
				key := studyStatusExamSlot{repeat: repeat, task: task, object: object}
				groups[key] = append(groups[key], run)
			}
			for _, group := range groups {
				last := group[len(group)-1]
				outcome, err := studyStatusRequire(last, "outcome")
				if err != nil {
					return nil, errors.New("Invalid exam run")
				}
				if !studyStatusEqual(outcome, "invalid") || float64(len(group)) > limit {
					finishedSlots++
				}
			}
		}
		result["exam"] = Object{"finished": finishedSlots, "total": runsValue, "attempts": len(examRuns)}
		var end Object
		if value, ok := log.last["exam_finished"]; ok && studyStatusTruthy(value) {
			end = value
		} else if value, ok := log.last["exam_closed"]; ok && studyStatusTruthy(value) {
			end = value
		}
		switch {
		case end != nil || !studyStatusTruthy(runsValue):
			result["next_action"] = "results"
		case func() bool { _, ok := log.last["study_exam_approved"]; return ok }():
			result["next_action"] = "exam"
		default:
			result["next_action"] = "confirm_common_exam"
		}
		if len(sealedRounds) != len(rows) {
			return nil, errors.New("Inconsistent study seal")
		}
		for i, raw := range sealedRounds {
			source, ok := raw.(Object)
			if !ok || source == nil {
				return nil, errors.New("Invalid study seal")
			}
			seconds, err := studyStatusRequire(source, "seconds")
			if err != nil {
				return nil, errors.New("Invalid study seal")
			}
			costs, err := studyStatusFieldObject(source, "costs")
			if err != nil {
				return nil, errors.New("Invalid study seal")
			}
			development, err := studyStatusFieldObject(costs, "development")
			if err != nil {
				return nil, errors.New("Invalid study seal")
			}
			total, err := studyStatusFieldObject(development, "total")
			if err != nil {
				return nil, errors.New("Invalid study seal")
			}
			requests, err := studyStatusRequire(total, "requests")
			if err != nil {
				return nil, errors.New("Invalid study seal")
			}
			rows[i]["seconds"], rows[i]["requests"] = seconds, requests
		}
		if end != nil {
			started, ok := log.last["exam_started"]
			if !ok || !studyStatusEqual(stripBackend(started), start) {
				return nil, errors.New("Unexpected study exam")
			}
			sitting := Object{}
			for key, value := range end {
				sitting[key] = value
			}
			status := "closed"
			if _, ok := log.last["exam_finished"]; ok {
				status = "finished"
			}
			sitting["status"] = status
			results, err := studyStatusFieldObject(end, "results")
			if err != nil {
				return nil, errors.New("Invalid exam record")
			}
			if rawBase, hasBase := results["baseline"]; hasBase && studyStatusTruthy(rawBase) {
				baseline, err := studyStatusFieldObject(results, "baseline")
				if err != nil {
					return nil, errors.New("Invalid exam record")
				}
				baselineMissing, err := studyStatusRequire(baseline, "without_valid_run")
				if err != nil {
					return nil, errors.New("Invalid exam record")
				}
				result["exam"].(Object)["baseline_missing"] = baselineMissing
			} else if start["mode"] != "benchmark" {
				return nil, errors.New("Invalid exam record")
			}
			if pr, hasPR := end["paired_report"]; hasPR && pr != nil {
				result["exam"].(Object)["paired_report"] = pr
			}
			var changed any
			changedLoaded := false
			for _, row := range rows {
				name, ok := row["name"].(string)
				if !ok {
					return nil, errors.New("Invalid study registration")
				}
				scoreValue, exists := results[name]
				if !exists || !studyStatusTruthy(scoreValue) {
					continue
				}
				score, ok := scoreValue.(Object)
				if !ok || score == nil {
					return nil, errors.New("Invalid exam score")
				}
				without, err := studyStatusRequire(score, "without_valid_run")
				if err != nil {
					return nil, errors.New("Invalid exam score")
				}
				if studyStatusTruthy(without) {
					continue
				}
				if !changedLoaded {
					changed, err = studyStatusRequire(end, "changed_since_start")
					if err != nil {
						return nil, errors.New("Invalid exam record")
					}
					changedLoaded = true
				}
				if studyStatusTruthy(changed) || status != "finished" {
					continue
				}
				aggregate, err := studyStatusRequire(score, "aggregate")
				if err != nil {
					return nil, errors.New("Invalid exam score")
				}
				row["score"] = aggregate
			}
			first, ok := sealedRounds[0].(Object)
			if !ok || first == nil {
				return nil, errors.New("Invalid study seal")
			}
			if _, arm := first["arm"]; arm {
				pairedRows := make([]any, 0, len(sealedRounds))
				for _, raw := range sealedRounds {
					source, ok := raw.(Object)
					if !ok || source == nil {
						return nil, errors.New("Invalid study seal")
					}
					copyRow := Object{}
					for key, value := range source {
						copyRow[key] = value
					}
					name, ok := copyRow["name"].(string)
					if !ok {
						return nil, errors.New("Invalid study seal")
					}
					if score, exists := results[name]; exists {
						copyRow["score"] = score
					} else {
						copyRow["score"] = nil
					}
					pairedRows = append(pairedRows, copyRow)
				}
				paired, err := studyPaired(pairedRows, sitting)
				if err != nil {
					return nil, err
				}
				for key, value := range paired {
					result[key] = value
				}
			}
		}
	}
	if busy {
		result["next_action"] = "status"
	}
	return result, nil
}
