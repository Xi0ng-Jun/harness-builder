package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
)

func experienceState(explicit, number string) (string, error) {
	if explicit != "" {
		return filepath.Abs(explicit)
	}
	root, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if number != "" {
		return experiment.StatePath(root, number), nil
	}
	_, state, err := experiment.LatestState(root)
	if err != nil || state != "" {
		return state, err
	}
	info, err := os.Lstat("project.toml")
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("No project.toml in current directory")
	}
	data, err := os.ReadFile("project.toml")
	if err != nil {
		return "", err
	}
	var cfg struct {
		State string `toml:"state"`
	}
	cfg.State = "state"
	if toml.Unmarshal(data, &cfg) != nil || strings.TrimSpace(cfg.State) == "" {
		return "", errors.New("Invalid project state path")
	}
	return filepath.Abs(cfg.State)
}

func experienceCLI(args []string) (int, bool) {
	var explicit, number, version string
	machine := false
	for len(args) > 0 && args[0] != "experience" {
		switch args[0] {
		case "--json":
			machine = true
			args = args[1:]
		case "--state", "--site", "--scenario":
			if len(args) < 2 {
				return 0, false
			}
			if args[0] == "--state" {
				explicit = args[1]
			}
			args = args[2:]
		default:
			return 0, false
		}
	}
	if len(args) == 0 {
		return 0, false
	}
	if len(args) > 1 && args[1] == "export" {
		return experienceExportCLI(args[2:], explicit, number, machine)
	}
	for i := 1; i < len(args); i++ {
		if args[i] == "--experiment" && number == "" && explicit == "" && i+1 < len(args) && experimentID.MatchString(args[i+1]) {
			i++
			number = args[i]
		} else if version == "" && args[i] != "" && !strings.HasPrefix(args[i], "-") {
			version = args[i]
		} else {
			return draftUsage(machine), true
		}
	}
	state, err := experienceState(explicit, number)
	var row plan.Object
	if err == nil {
		row, err = experiment.Experience(state, version)
	}
	code := 0
	if err != nil {
		if !machine {
			fmt.Fprintln(os.Stderr, "hb-host:", err)
			return 1, true
		}
		code = 1
		tag, action := "REQUEST_REFUSED", "resolve_issues"
		if err.Error() == "No project.toml in current directory" {
			tag, action = "PROJECT_REQUIRED", "init"
		}
		row = plan.Object{"issues": []plan.Object{plan.Issue(tag, "experience", err.Error())}, "next_action": action}
	} else if machine {
		row["issues"] = []plan.Object{}
	}
	if machine {
		row["schema_version"], row["stage"], row["ready"] = 1, "experience", code == 0
	}
	enc := json.NewEncoder(os.Stdout)
	if !machine {
		enc.SetIndent("", "  ")
	}
	if enc.Encode(row) != nil {
		return 1, true
	}
	return code, true
}

func experienceExportCLI(args []string, explicit, number string, machine bool) (int, bool) {
	dest, format := "", ""
	includeDelivered := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--include-delivered":
			if includeDelivered {
				return draftUsage(machine), true
			}
			includeDelivered = true
		case arg == "--experiment":
			if number != "" || explicit != "" || i+1 >= len(args) || !experimentID.MatchString(args[i+1]) {
				return draftUsage(machine), true
			}
			number = args[i+1]
			i++
		case arg == "--format":
			if format != "" || i+1 >= len(args) || args[i+1] != "jsonl" {
				return draftUsage(machine), true
			}
			format = args[i+1]
			i++
		case arg == "" || strings.HasPrefix(arg, "-"):
			return draftUsage(machine), true
		default:
			if dest != "" {
				return draftUsage(machine), true
			}
			dest = arg
		}
	}
	if dest == "" {
		return draftUsage(machine), true
	}
	state, err := experienceState(explicit, number)
	if err != nil {
		return experienceExportFailure(machine, "REQUEST_REFUSED", "resolve_issues", err)
	}
	row, err := experiment.ExportExperienceWithOptions(state, dest, experiment.ExportExperienceOptions{IncludeDelivered: includeDelivered})
	if err != nil {
		return experienceExportFailure(machine, "EXPORT_REFUSED", "resolve_issues", err)
	}
	if machine {
		if json.NewEncoder(os.Stdout).Encode(row) != nil {
			return 1, true
		}
		return 0, true
	}
	fmt.Printf("Exported %v experience records to %s\n", row["records"], row["export"])
	return 0, true
}

func experienceExportFailure(machine bool, code, action string, err error) (int, bool) {
	if err.Error() == "No project.toml in current directory" {
		code, action = "PROJECT_REQUIRED", "init"
	}
	if machine {
		row := plan.Object{
			"schema_version": 1,
			"stage":          "experience_export",
			"ready":          false,
			"issues":         []plan.Object{plan.Issue(code, "experience", err.Error())},
			"next_action":    action,
		}
		_ = json.NewEncoder(os.Stdout).Encode(row)
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", err)
	}
	return 1, true
}
