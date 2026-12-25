package plan

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"harness-builder/internal/identity"
)

var durationPattern = regexp.MustCompile(`^[1-9][0-9]{0,6}[smh]$`)
var experimentPattern = regexp.MustCompile(`^[0-9]{6}$`)

func Duration(text string) (int, error) {
	if !durationPattern.MatchString(text) {
		return 0, errors.New("Use --time-limit 30m, 2h or 90s.")
	}
	n, _ := strconv.Atoi(text[:len(text)-1])
	return n * map[byte]int{'s': 1, 'm': 60, 'h': 3600}[text[len(text)-1]], nil
}

func nextNumber(root string) (string, error) {
	dir := root
	for _, part := range []string{".hb", "experiments"} {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return "000001", nil
		}
		if err != nil || !info.IsDir() {
			return "", errors.New("Use a real .hb/experiments directory, not a link.")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	number := 0
	for _, e := range entries {
		if experimentPattern.MatchString(e.Name()) {
			number, _ = strconv.Atoi(e.Name())
		}
	}
	if number >= 999999 {
		return "", errors.New("experiment ID range exhausted")
	}
	return fmt.Sprintf("%06d", number+1), nil
}

// Experiment budgets are separate from the reusable project. Preview does not
// create a directory, start the clock or consume the next experiment number.
func (p *Plan) Configure(total, development string) error {
	if len(p.Project.ExamTasks()) == 0 {
		return errors.New("SPLIT_REQUIRED: independent reserved cases are required. For one case use plan --test-one.")
	}
	if total == "" {
		total = "30m"
	}
	if development == "" {
		development = total
	}
	seconds, err := Duration(total)
	if err != nil {
		return err
	}
	dev, err := Duration(development)
	if err != nil {
		return err
	}
	if dev > seconds {
		return errors.New("Development time cannot exceed the optimization window.")
	}
	number, err := nextNumber(p.Project.Root)
	if err != nil {
		return err
	}
	return p.BindExperiment(Object{"id": number, "seconds": seconds, "development_seconds": dev})
}

func (p *Plan) BindExperiment(exp Object) error {
	if p.Scenario != nil {
		if exp["id"] != ScenarioExperimentID {
			return errors.New("invalid experiment settings")
		}
		p.Experiment = exp
		return nil
	}
	id, _ := exp["id"].(string)
	total, _ := exp["seconds"].(int)
	dev, _ := exp["development_seconds"].(int)
	if !experimentPattern.MatchString(id) || id == "000000" || total < 1 || total > 9999999*3600 || dev < 1 || dev > total || len(exp) != 3 || len(p.Project.ExamTasks()) == 0 {
		return errors.New("invalid experiment settings")
	}
	p.Experiment = exp
	// A separately approved optimization has its own clock. Never update the
	// project file or carry its intake window into the experiment identity.
	delete(p.Inputs, "deadline")
	delete(p.Summary, "deadline")
	p.Inputs["experiment"] = exp
	p.Inputs["limits"].(Object)["dev_seconds"] = float64(dev)
	digest, err := identity.Digest(p.Inputs)
	if err != nil {
		return err
	}
	p.ID = digest
	p.Summary["experiment"], p.Summary["plan_id"] = exp, digest
	p.Summary["budget"].(Object)["developer"].(Object)["seconds"] = dev
	return nil
}

func (p *Plan) CheckNumber() error {
	if p.Scenario != nil {
		return nil
	}
	number, err := nextNumber(p.Project.Root)
	if err != nil {
		return err
	}
	if number != p.Experiment["id"] {
		return errors.New("PLAN_CHANGED: experiment number changed; preview again")
	}
	return nil
}

func (p *Plan) Optimization(given, total, dev, target string) (Object, int) {
	result, _ := p.Preview(given, nil)
	delete(result, "optimization")
	if target == "baseline" && p.Inputs["baseline_import"] == nil {
		budget := maps.Clone(result["budget"].(Object))
		n := len(p.Project.Tasks.Practice)
		reruns := p.Inputs["exam"].(Object)["invalid_reruns"].(int)
		budget["baseline"] = Object{"runs": n, "max_runs": n * (1 + reruns)}
		result["budget"] = budget
	}
	if total == "" {
		total = "30m"
	}
	cmd := []string{"hb-host"}
	if given != "" {
		cmd = append(cmd, "--site", given)
	}
	cmd = append(cmd, "optimize", "--time-limit", total)
	if result["ready"] != true {
		cmd = append(cmd, "--test")
	}
	if dev != "" {
		cmd = append(cmd, "--development-time", dev)
	}
	if p.assetOpts != nil {
		if p.assetOpts.Researcher != "" {
			cmd = append(cmd, "--researcher", p.assetOpts.Researcher)
		}
		for _, exp := range p.assetOpts.Experience {
			cmd = append(cmd, "--experience", exp)
		}
		for _, sk := range p.assetOpts.Skills {
			cmd = append(cmd, "--skills", sk)
		}
		if p.assetOpts.MemoryPack != "" {
			cmd = append(cmd, "--memory-pack", p.assetOpts.MemoryPack)
		}
	}
	result["next_command"] = cmd
	for _, issue := range result["issues"].([]Object) {
		if issue["code"] == "VALIDATION_REQUIRED" || issue["code"] == "VALIDATION_DAMAGED" {
			issue["message"] = "Validate the fixed scorer with optimize --test before launch."
		}
	}
	if result["launch_ready"] == true {
		result["next_action"] = "confirm_plan"
		return result, 0
	}
	if result["ready"] == true {
		result["next_action"] = "configure_model"
	}
	return result, 1
}
