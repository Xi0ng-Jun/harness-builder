package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/skills"
)

func assetsCommandsCLI(args []string) (int, bool) {
	var explicit, siteGiven string
	machine := false
	cur := args
	for len(cur) > 0 {
		switch cur[0] {
		case "--json":
			machine = true
			cur = cur[1:]
		case "--state":
			if len(cur) < 2 {
				return 0, false
			}
			explicit = cur[1]
			cur = cur[2:]
		case "--site":
			if len(cur) < 2 {
				return 0, false
			}
			siteGiven = cur[1]
			cur = cur[2:]
		case "--scenario":
			if len(cur) < 2 {
				return 0, false
			}
			cur = cur[2:]
		default:
			goto dispatch
		}
	}
dispatch:
	if len(cur) == 0 {
		return 0, false
	}
	switch cur[0] {
	case "researcher":
		return researcherCLI(cur[1:], explicit, machine), true
	case "skill":
		return skillCLI(cur[1:], explicit, siteGiven, machine), true
	case "assets":
		return assetsListCLI(cur[1:], explicit, machine), true
	default:
		return 0, false
	}
}

func emitAssetFailure(machine bool, stage, code, path, msg, action string, exitCode int) int {
	if machine {
		row := plan.Object{
			"schema_version": 1,
			"stage":          stage,
			"ready":          false,
			"issues":         []plan.Object{plan.Issue(code, path, msg)},
			"next_action":    action,
		}
		_ = json.NewEncoder(os.Stdout).Encode(row)
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", msg)
	}
	return exitCode
}

func researcherCLI(args []string, explicit string, machine bool) int {
	const usage = "Use researcher [list] [--experiment NUMBER] or researcher export DIR --version rN [--experiment NUMBER]."
	if len(args) == 0 || args[0] == "list" || strings.HasPrefix(args[0], "--") {
		rest := args
		if len(rest) > 0 && rest[0] == "list" {
			rest = rest[1:]
		}
		number := ""
		for i := 0; i < len(rest); i++ {
			if rest[i] == "--experiment" && number == "" && explicit == "" && i+1 < len(rest) && experimentID.MatchString(rest[i+1]) {
				number = rest[i+1]
				i++
			} else {
				return emitAssetFailure(machine, "researcher", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
			}
		}
		state, err := experienceState(explicit, number)
		if err != nil || state == "" {
			return emitAssetFailure(machine, "researcher", "NO_EXPERIMENT", "researcher", "No experiment available.", "optimize", 1)
		}
		row, err := experiment.ListResearchers(state)
		if err != nil {
			return emitAssetFailure(machine, "researcher", "REQUEST_REFUSED", "researcher", err.Error(), "resolve_issues", 1)
		}
		if machine {
			row["schema_version"], row["stage"], row["ready"], row["issues"] = 1, "researcher", true, []any{}
			_ = json.NewEncoder(os.Stdout).Encode(row)
			return 0
		}
		b, _ := json.MarshalIndent(row, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	if args[0] != "export" {
		return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
	}
	dest, ver, number := "", "", ""
	for i := 1; i < len(args); i++ {
		arg := args[i]
		key, inline, hasInline := strings.Cut(arg, "=")
		switch {
		case key == "--version":
			if ver != "" {
				return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
			}
			if !hasInline {
				if i+1 >= len(args) {
					return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
				}
				i++
				inline = args[i]
			}
			ver = inline
		case key == "--experiment":
			if number != "" || explicit != "" {
				return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
			}
			if !hasInline {
				if i+1 >= len(args) {
					return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
				}
				i++
				inline = args[i]
			}
			if !experimentID.MatchString(inline) {
				return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
			}
			number = inline
		case arg == "" || strings.HasPrefix(arg, "-"):
			return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
		default:
			if dest != "" {
				return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
			}
			dest = arg
		}
	}
	if dest == "" || ver == "" {
		return emitAssetFailure(machine, "researcher_export", "USAGE_ERROR", "researcher", usage, "check_usage", 2)
	}
	state, err := experienceState(explicit, number)
	if err != nil || state == "" {
		return emitAssetFailure(machine, "researcher_export", "NO_EXPERIMENT", "researcher", "No experiment available.", "optimize", 1)
	}
	row, err := experiment.ExportResearcher(state, dest, ver)
	if err != nil {
		return emitAssetFailure(machine, "researcher_export", "EXPORT_REFUSED", "researcher", err.Error(), "resolve_issues", 1)
	}
	if machine {
		_ = json.NewEncoder(os.Stdout).Encode(row)
	} else {
		fmt.Printf("Exported researcher %v to %s\n", row["version"], row["export"])
	}
	return 0
}

func skillStoreRoots(root, explicit, number string) ([]string, error) {
	roots := []string{}
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return nil, err
		}
		return []string{filepath.Join(abs, "skills")}, nil
	}
	if number != "" {
		return []string{filepath.Join(experiment.StatePath(root, number), "skills")}, nil
	}
	roots = append(roots, filepath.Join(root, ".hb", "skills"))
	if _, latest, err := experiment.LatestState(root); err == nil && latest != "" {
		roots = append(roots, filepath.Join(latest, "skills"))
	}
	base := filepath.Join(root, ".hb", "experiments")
	if items, err := os.ReadDir(base); err == nil {
		for _, it := range items {
			if it.IsDir() && experimentID.MatchString(it.Name()) {
				roots = append(roots, filepath.Join(base, it.Name(), "state", "skills"))
			}
		}
	}
	return roots, nil
}

func skillCLI(args []string, explicit, siteGiven string, machine bool) int {
	const usage = "Use skill list [--experiment NUMBER] | skill export NAME DIR [--experiment NUMBER] | skill import DIR [--name NAME] [--dependencies a,b] [--task-type t1,t2] | skill promote NAME --status validated|active|deprecated|rejected [--version N] [--reason TEXT]."
	if len(args) == 0 {
		return emitAssetFailure(machine, "skill", "USAGE_ERROR", "skill", usage, "check_usage", 2)
	}
	root, err := os.Getwd()
	if err != nil {
		return emitAssetFailure(machine, "skill", "CONFIG_INVALID", "skill", err.Error(), "resolve_issues", 1)
	}
	switch args[0] {
	case "list":
		number := ""
		for i := 1; i < len(args); i++ {
			if args[i] == "--experiment" && number == "" && explicit == "" && i+1 < len(args) && experimentID.MatchString(args[i+1]) {
				number = args[i+1]
				i++
			} else {
				return emitAssetFailure(machine, "skill_list", "USAGE_ERROR", "skill", usage, "check_usage", 2)
			}
		}
		roots, err := skillStoreRoots(root, explicit, number)
		if err != nil {
			return emitAssetFailure(machine, "skill_list", "REQUEST_REFUSED", "skill", err.Error(), "resolve_issues", 1)
		}
		items, err := skills.List(roots...)
		if err != nil {
			return emitAssetFailure(machine, "skill_list", "REQUEST_REFUSED", "skill", err.Error(), "resolve_issues", 1)
		}
		action := "none"
		if len(items) > 0 {
			action = "review_skills"
		}
		row := plan.Object{
			"schema_version": 1,
			"stage":          "skill_list",
			"ready":          true,
			"issues":         []any{},
			"next_action":    action,
			"skills":         items,
		}
		if machine {
			_ = json.NewEncoder(os.Stdout).Encode(row)
		} else if len(items) == 0 {
			fmt.Println("No registered skills.")
		} else {
			for _, it := range items {
				fmt.Printf("%s  v%v  %s  %s\n", it["name"], it["version"], it["status"], it["hash"])
			}
		}
		return 0

	case "export":
		name, dest, number := "", "", ""
		for i := 1; i < len(args); i++ {
			arg := args[i]
			if arg == "--experiment" {
				if number != "" || explicit != "" || i+1 >= len(args) || !experimentID.MatchString(args[i+1]) {
					return emitAssetFailure(machine, "skill_export", "USAGE_ERROR", "skill", usage, "check_usage", 2)
				}
				number = args[i+1]
				i++
			} else if arg == "" || strings.HasPrefix(arg, "-") {
				return emitAssetFailure(machine, "skill_export", "USAGE_ERROR", "skill", usage, "check_usage", 2)
			} else if name == "" {
				name = arg
			} else if dest == "" {
				dest = arg
			} else {
				return emitAssetFailure(machine, "skill_export", "USAGE_ERROR", "skill", usage, "check_usage", 2)
			}
		}
		if name == "" || dest == "" {
			return emitAssetFailure(machine, "skill_export", "USAGE_ERROR", "skill", usage, "check_usage", 2)
		}
		roots, err := skillStoreRoots(root, explicit, number)
		if err != nil {
			return emitAssetFailure(machine, "skill_export", "EXPORT_REFUSED", "skill", err.Error(), "resolve_issues", 1)
		}
		out, err := skills.Export(roots, name, dest)
		if err != nil {
			return emitAssetFailure(machine, "skill_export", "EXPORT_REFUSED", "skill", err.Error(), "resolve_issues", 1)
		}
		out["schema_version"], out["stage"], out["ready"], out["issues"], out["next_action"] = 1, "skill_export", true, []any{}, "review_export"
		if machine {
			_ = json.NewEncoder(os.Stdout).Encode(out)
		} else {
			fmt.Printf("Exported skill %s (v%v) to %s\n", name, out["version"], out["export"])
		}
		return 0

	case "import":
		dir, name, depsCSV, tasksCSV := "", "", "", ""
		for i := 1; i < len(args); i++ {
			arg := args[i]
			key, val, inline := strings.Cut(arg, "=")
			switch key {
			case "--name", "--dependencies", "--task-type":
				if !inline {
					if i+1 >= len(args) {
						return emitAssetFailure(machine, "skill_import", "USAGE_ERROR", "skill", usage, "check_usage", 2)
					}
					i++
					val = args[i]
				}
				switch key {
				case "--name":
					if name != "" {
						return emitAssetFailure(machine, "skill_import", "USAGE_ERROR", "skill", usage, "check_usage", 2)
					}
					name = val
				case "--dependencies":
					if depsCSV != "" {
						return emitAssetFailure(machine, "skill_import", "USAGE_ERROR", "skill", usage, "check_usage", 2)
					}
					depsCSV = val
				case "--task-type":
					if tasksCSV != "" {
						return emitAssetFailure(machine, "skill_import", "USAGE_ERROR", "skill", usage, "check_usage", 2)
					}
					tasksCSV = val
				}
			default:
				if arg == "" || strings.HasPrefix(arg, "-") || dir != "" {
					return emitAssetFailure(machine, "skill_import", "USAGE_ERROR", "skill", usage, "check_usage", 2)
				}
				dir = arg
			}
		}
		if dir == "" {
			return emitAssetFailure(machine, "skill_import", "USAGE_ERROR", "skill", usage, "check_usage", 2)
		}
		return skillImportRun(root, explicit, siteGiven, dir, name, depsCSV, tasksCSV, machine)

	case "promote":
		name, status, reason := "", "", ""
		ver := 0
		for i := 1; i < len(args); i++ {
			arg := args[i]
			key, val, inline := strings.Cut(arg, "=")
			switch key {
			case "--status", "--version", "--reason":
				if !inline {
					if i+1 >= len(args) {
						return emitAssetFailure(machine, "skill_promote", "USAGE_ERROR", "skill", usage, "check_usage", 2)
					}
					i++
					val = args[i]
				}
				switch key {
				case "--status":
					status = val
				case "--reason":
					reason = val
				case "--version":
					n, nerr := strconv.Atoi(strings.TrimPrefix(val, "v"))
					if nerr != nil || n <= 0 {
						return emitAssetFailure(machine, "skill_promote", "USAGE_ERROR", "skill", usage, "check_usage", 2)
					}
					ver = n
				}
			default:
				if arg == "" || strings.HasPrefix(arg, "-") || name != "" {
					return emitAssetFailure(machine, "skill_promote", "USAGE_ERROR", "skill", usage, "check_usage", 2)
				}
				name = arg
			}
		}
		if name == "" || status == "" {
			return emitAssetFailure(machine, "skill_promote", "USAGE_ERROR", "skill", usage, "check_usage", 2)
		}
		storeRoot := filepath.Join(root, ".hb", "skills")
		if explicit != "" {
			abs, _ := filepath.Abs(explicit)
			storeRoot = filepath.Join(abs, "skills")
		}
		rec, err := skills.Promote(storeRoot, name, ver, status, reason, nil)
		if err != nil {
			return emitAssetFailure(machine, "skill_promote", "REQUEST_REFUSED", "skill", err.Error(), "resolve_issues", 1)
		}
		rec["schema_version"], rec["stage"], rec["ready"], rec["issues"], rec["next_action"] = 1, "skill_promote", true, []any{}, "review_skills"
		if machine {
			_ = json.NewEncoder(os.Stdout).Encode(rec)
		} else {
			fmt.Printf("Promoted skill %s (v%v) to %s\n", name, rec["to_version"], status)
		}
		return 0
	}
	return emitAssetFailure(machine, "skill", "USAGE_ERROR", "skill", usage, "check_usage", 2)
}

func skillImportRun(root, explicit, siteGiven, dir, overrideName, depsCSV, tasksCSV string, machine bool) int {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return emitAssetFailure(machine, "skill_import", "REQUEST_REFUSED", "skill", err.Error(), "resolve_issues", 1)
	}
	absDir = filepath.Clean(absDir)
	// Reject overlap with protected project files if a project.toml is present.
	if p, perr := project.Load(root, siteGiven); perr == nil && p != nil {
		for _, protected := range []string{
			filepath.Join(p.Root, "private"),
			filepath.Join(p.Root, "project.toml"),
			filepath.Join(p.Root, "site.toml"),
		} {
			cleanP := filepath.Clean(protected)
			if absDir == cleanP || strings.HasPrefix(absDir, cleanP+string(filepath.Separator)) || strings.HasPrefix(cleanP, absDir+string(filepath.Separator)) {
				return emitAssetFailure(machine, "skill_import", "REQUEST_REFUSED", "skill", "skill directory overlaps protected project files", "resolve_issues", 1)
			}
		}
	}
	found, err := skills.Discover(absDir)
	if err != nil {
		return emitAssetFailure(machine, "skill_import", "REQUEST_REFUSED", "skill", err.Error(), "resolve_issues", 1)
	}
	if overrideName != "" && len(found) != 1 {
		return emitAssetFailure(machine, "skill_import", "REQUEST_REFUSED", "skill", "--name requires importing a single skill directory", "resolve_issues", 1)
	}
	storeRoot := filepath.Join(root, ".hb", "skills")
	if explicit != "" {
		absExp, _ := filepath.Abs(explicit)
		storeRoot = filepath.Join(absExp, "skills")
	}
	extraDeps := splitCSV(depsCSV)
	extraTasks := splitCSV(tasksCSV)
	imported := []skills.Object{}
	for _, sk := range found {
		chosenName := sk.Name
		if overrideName != "" {
			chosenName = overrideName
		}
		deps := append([]string{}, sk.Dependencies...)
		deps = append(deps, extraDeps...)
		scope := sk.Scope
		if scope == nil {
			scope = skills.Object{}
		}
		if len(extraTasks) > 0 {
			scope["task_type"] = extraTasks
		}
		entry, _, serr := skills.Save(storeRoot, skills.SaveSpec{
			Name:         chosenName,
			Description:  sk.Description,
			SourceDir:    sk.Dir,
			Origin:       skills.Object{"imported_from": sk.Origin},
			Dependencies: deps,
			Scope:        scope,
			Evidence:     sk.Evidence,
		})
		if serr != nil {
			return emitAssetFailure(machine, "skill_import", "REQUEST_REFUSED", "skill", serr.Error(), "resolve_issues", 1)
		}
		imported = append(imported, entry)
	}
	row := plan.Object{
		"schema_version": 1,
		"stage":          "skill_import",
		"ready":          true,
		"issues":         []any{},
		"next_action":    "review_skills",
		"imported":       imported,
		"count":          len(imported),
	}
	if len(imported) == 1 {
		row["skill"] = imported[0]
	}
	if machine {
		_ = json.NewEncoder(os.Stdout).Encode(row)
	} else {
		for _, it := range imported {
			fmt.Printf("Imported skill %s (v%v, status=%s)\n", it["name"], it["version"], it["status"])
		}
	}
	return 0
}

func assetsListCLI(args []string, explicit string, machine bool) int {
	const usage = "Use assets list [--experiment NUMBER]."
	rest := args
	if len(rest) > 0 && rest[0] == "list" {
		rest = rest[1:]
	} else if len(rest) > 0 && !strings.HasPrefix(rest[0], "--") {
		return emitAssetFailure(machine, "assets", "USAGE_ERROR", "assets", usage, "check_usage", 2)
	}
	number := ""
	for i := 0; i < len(rest); i++ {
		if rest[i] == "--experiment" && number == "" && explicit == "" && i+1 < len(rest) && experimentID.MatchString(rest[i+1]) {
			number = rest[i+1]
			i++
		} else {
			return emitAssetFailure(machine, "assets", "USAGE_ERROR", "assets", usage, "check_usage", 2)
		}
	}
	root, err := os.Getwd()
	if err != nil {
		return emitAssetFailure(machine, "assets", "CONFIG_INVALID", "assets", err.Error(), "resolve_issues", 1)
	}
	state := ""
	if explicit != "" {
		state, _ = filepath.Abs(explicit)
	} else if number != "" {
		state = experiment.StatePath(root, number)
		if _, err := os.Lstat(filepath.Join(state, "ledger/ledger.jsonl")); err != nil {
			return emitAssetFailure(machine, "assets", "NO_EXPERIMENT", "assets", "No experiment available.", "optimize", 1)
		}
	} else if _, latest, lerr := experiment.LatestState(root); lerr == nil && latest != "" {
		state = latest
	}
	row, err := experiment.ListAssets(root, state)
	if err != nil {
		return emitAssetFailure(machine, "assets", "REQUEST_REFUSED", "assets", err.Error(), "resolve_issues", 1)
	}
	if machine {
		_ = json.NewEncoder(os.Stdout).Encode(row)
		return 0
	}
	fmt.Printf("Experiment: %v\n", row["experiment"])
	fmt.Printf("Delivery: %v\n", row["delivery"] != nil)
	fmt.Printf("Archive: %v\n", row["archive"] != nil)
	fmt.Printf("Researchers: %d\n", len(row["researchers"].([]experiment.Object)))
	fmt.Printf("Experience: %d\n", len(row["experience"].([]experiment.Object)))
	fmt.Printf("Skills: %d\n", len(row["skills"].([]skills.Object)))
	return 0
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}
