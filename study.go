package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
)

var errNotStudy = errors.New("not a study command")

type studyInvocation struct {
	options experiment.StudyOptions
	given   string
}

func studyFlagValue(args []string, i *int, key, value string, inline, allowDash bool) (string, error) {
	if !inline {
		*i = *i + 1
		if *i >= len(args) {
			return "", fmt.Errorf("missing value for %s", key)
		}
		value = args[*i]
	}
	if value == "" {
		return "", fmt.Errorf("%s requires a non-empty value", key)
	}
	if !allowDash && !inline && strings.HasPrefix(value, "-") {
		return "", fmt.Errorf("missing value for %s", key)
	}
	return value, nil
}

func parseStudy(args []string, given string) (studyInvocation, error) {
	inv := studyInvocation{given: given, options: experiment.StudyOptions{Pairs: 1}}
	found := false
	for _, arg := range args {
		if arg == "study" {
			found = true
			break
		}
	}
	if !found {
		return inv, errNotStudy
	}
	seen := map[string]bool{}
	state := ""
	i := 0
	for {
		if i >= len(args) {
			return inv, errNotStudy
		}
		if args[i] == "study" {
			i++
			break
		}
		arg := args[i]
		key, value, inline := strings.Cut(arg, "=")
		if !strings.HasPrefix(key, "-") {
			return inv, errNotStudy
		}
		switch key {
		case "--state", "--site", "--sandbox":
		default:
			for _, later := range args[i:] {
				if later == "study" {
					return inv, fmt.Errorf("unknown option %s", key)
				}
			}
			return inv, errNotStudy
		}
		if seen[key] {
			return inv, fmt.Errorf("%s specified more than once", key)
		}
		value, err := studyFlagValue(args, &i, key, value, inline, false)
		if err != nil {
			return inv, err
		}
		seen[key] = true
		switch key {
		case "--state":
			state = value
		case "--site":
			inv.given = value
		case "--sandbox":
			if value != "local" {
				return inv, errors.New("study --sandbox only supports local")
			}
		}
		i++
	}
	for i < len(args) {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			if inv.options.Action != "" {
				return inv, fmt.Errorf("unexpected study argument %q", arg)
			}
			switch arg {
			case "plan", "run", "status", "results", "seal", "exam":
				inv.options.Action = arg
			default:
				return inv, fmt.Errorf("unknown study action %q", arg)
			}
			i++
			continue
		}
		key, value, inline := strings.Cut(arg, "=")
		switch key {
		case "--sandbox", "--experience", "--researcher", "--compare-tool", "--pairs", "--min-delta", "--max-requests", "--accept-plan", "--include-baseline":
		default:
			return inv, fmt.Errorf("unknown study option %s", key)
		}
		if seen[key] {
			return inv, fmt.Errorf("%s specified more than once", key)
		}
		if key == "--include-baseline" && !inline {
			inv.options.IncludeBaseline = true
			seen[key] = true
			i++
			continue
		}
		allowDash := key == "--pairs" || key == "--min-delta" || key == "--max-requests"
		value, err := studyFlagValue(args, &i, key, value, inline, allowDash)
		if err != nil {
			return inv, err
		}
		switch key {
		case "--include-baseline":
			b, err := strconv.ParseBool(value)
			if err != nil {
				return inv, fmt.Errorf("invalid --include-baseline value %q: expected true or false", value)
			}
			inv.options.IncludeBaseline = b
		case "--sandbox":
			if value != "local" {
				return inv, errors.New("study --sandbox only supports local")
			}
		case "--experience":
			inv.options.Experience = value
		case "--researcher":
			inv.options.Researcher = value
		case "--compare-tool":
			inv.options.CompareTool = value
		case "--pairs":
			n, err := strconv.Atoi(value)
			if err != nil {
				return inv, fmt.Errorf("invalid --pairs value %q: expected an integer", value)
			}
			inv.options.Pairs = n
		case "--min-delta":
			f, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return inv, fmt.Errorf("invalid --min-delta value %q: expected a number", value)
			}
			inv.options.MinDelta = f
		case "--max-requests":
			n, err := strconv.Atoi(value)
			if err != nil {
				return inv, fmt.Errorf("invalid --max-requests value %q: expected an integer", value)
			}
			inv.options.MaxRequests = n
		case "--accept-plan":
			inv.options.Accept = value
		}
		seen[key] = true
		i++
	}
	if inv.options.Action == "" {
		return inv, errors.New("study requires an action: plan, run, status, results, seal, or exam")
	}
	if inv.options.Experience != "" && inv.options.Researcher != "" {
		return inv, errors.New("--experience and --researcher are mutually exclusive")
	}
	if inv.options.CompareTool != "" && (inv.options.Experience != "" || inv.options.Researcher != "") {
		return inv, errors.New("--compare-tool cannot be combined with --experience or --researcher")
	}
	if state == "" {
		root, err := os.Getwd()
		if err != nil {
			return inv, fmt.Errorf("determine current directory: %w", err)
		}
		inv.options.Root = filepath.Join(root, ".hb", "studies", "default")
	} else {
		root, err := filepath.Abs(state)
		if err != nil {
			return inv, fmt.Errorf("invalid --state path %q: %w", state, err)
		}
		inv.options.Root = root
	}
	return inv, nil
}

func studyUsage(jsonMode bool, message string) int {
	if jsonMode {
		_ = json.NewEncoder(os.Stdout).Encode(plan.Object{
			"schema_version": 1,
			"stage":          "arguments",
			"ready":          false,
			"plan_id":        nil,
			"evaluation_id":  nil,
			"issues":         []plan.Object{plan.Issue("USAGE_ERROR", "argv", message)},
			"next_action":    "check_usage",
			"next_command":   []string{"hb-host", "--help"},
		})
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", message)
	}
	return 2
}

func studyErrorCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "TIME_LIMIT"
	}
	if errors.Is(err, context.Canceled) {
		return "STOPPED"
	}
	if strings.HasPrefix(err.Error(), "No project.toml") {
		return "PROJECT_REQUIRED"
	}
	tag, _, ok := strings.Cut(err.Error(), ":")
	if ok && tag != "" {
		valid := true
		for _, r := range tag {
			if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
				valid = false
				break
			}
		}
		if valid {
			return tag
		}
	}
	return "REQUEST_REFUSED"
}

func studyFailure(jsonMode bool, err error) int {
	message := err.Error()
	code := studyErrorCode(err)
	if errors.Is(err, context.Canceled) {
		message = "Study interrupted; resume the same approved action."
	}
	action := "resolve_issues"
	switch code {
	case "PLAN_CHANGED":
		action = "plan"
	case "PROJECT_REQUIRED":
		action = "init"
	case "TIME_LIMIT":
		action = "review_budget"
	case "MODEL_ENV_REQUIRED":
		action = "configure_model"
	}
	if jsonMode {
		issue := plan.Issue(code, "study", message)
		issue["requires_user"] = action == "plan" || action == "init" || action == "review_budget" || action == "configure_model"
		_ = json.NewEncoder(os.Stdout).Encode(plan.Object{
			"schema_version": 1,
			"stage":          "study",
			"ready":          false,
			"plan_id":        nil,
			"evaluation_id":  nil,
			"issues":         []plan.Object{issue},
			"next_action":    action,
		})
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", message)
	}
	return 1
}

func studyStatusText(row plan.Object) {
	state := "idle"
	if busy, _ := row["busy"].(bool); busy {
		state = "busy"
	}
	fmt.Printf("Study (%s): %v/%v rounds finished, %v delivered\n", state, row["finished"], row["total"], row["delivered"])
	if rounds, ok := row["rounds"].([]any); ok {
		for _, raw := range rounds {
			round, ok := raw.(plan.Object)
			if !ok {
				continue
			}
			arm := fmt.Sprint(round["arm"])
			if arm == "<nil>" {
				arm = fmt.Sprint(round["method"])
			}
			if tool, ok := round["tool"]; ok && tool != nil {
				arm += " " + fmt.Sprint(tool)
			}
			launched := "-"
			if list, ok := round["launched"].([]any); ok && len(list) > 0 {
				names := make([]string, len(list))
				for i, name := range list {
					names[i] = fmt.Sprint(name)
				}
				launched = strings.Join(names, ",")
			}
			selected, delivery, score := "-", "-", "-"
			if value := round["selected"]; value != nil {
				selected = fmt.Sprint(value)
			}
			if value := round["delivery"]; value != nil {
				delivery = fmt.Sprint(value)
			}
			if value := round["score"]; value != nil {
				score = fmt.Sprint(value)
			}
			fmt.Printf("%v  %v  %s  %v  launched=%s  selected=%s  delivery=%s  score=%s  requests=%v  seconds=%v\n",
				round["name"], round["pair"], arm, round["phase"], launched, selected, delivery, score, round["requests"], round["seconds"])
		}
	}
	if exam, ok := row["exam"].(plan.Object); ok && exam != nil {
		fmt.Printf("Exam: %v/%v slots finished, %v attempts\n", exam["finished"], exam["total"], exam["attempts"])
	}
	for _, key := range []string{"transfer", "tool_effect"} {
		if transfer, ok := row[key].(plan.Object); ok && transfer != nil {
			fmt.Printf("Complete pairs: %v/%v; mean %v: %v\n", transfer["complete_pairs"], transfer["total_pairs"], transfer["contrast"], transfer["mean_delta"])
		}
	}
	fmt.Printf("Next: %v\n", row["next_action"])
}

func studyCLI(args []string, given string, jsonMode bool) (int, bool) {
	if len(args) == 0 || !standalone() {
		return 0, false
	}
	inv, err := parseStudy(args, given)
	if errors.Is(err, errNotStudy) {
		return 0, false
	}
	if err != nil {
		return studyUsage(jsonMode, err.Error()), true
	}
	opts := inv.options
	opts.Version = version
	opts.Method = packagedMethod
	var p *plan.Plan
	switch opts.Action {
	case "plan", "run", "seal", "exam":
		p, err = resolveStatic(inv.given)
	}
	if err != nil {
		return studyFailure(jsonMode, err), true
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	row, err := experiment.Study(ctx, p, opts)
	cancel()
	if err != nil {
		return studyFailure(jsonMode, err), true
	}
	if jsonMode {
		if json.NewEncoder(os.Stdout).Encode(row) != nil {
			return 1, true
		}
		return 0, true
	}
	if opts.Action == "status" {
		studyStatusText(row)
		return 0, true
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if enc.Encode(row) != nil {
		return 1, true
	}
	return 0, true
}
