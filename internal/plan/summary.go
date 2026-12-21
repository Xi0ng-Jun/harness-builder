package plan

import "maps"

func Issue(code, path, message string) Object {
	return Object{"code": code, "path": path, "message": message, "requires_user": false}
}

func (p *Plan) Preview(given string, sample Object) (Object, int) {
	result := maps.Clone(p.Summary)
	prefix := []string{"hb-host"}
	if given != "" {
		prefix = append(prefix, "--site", given)
	}
	report := p.Session.Read()
	result["issues"] = []Object{}
	result["ready"], result["launch_ready"] = false, false
	if report.Reason == "VALIDATION_INCOMPLETE" {
		result["validation_progress"] = report.Report
	} else if report.Report != nil {
		result["validation"] = report.Report
	}
	trial := len(p.Project.Tasks.Exam) == 0
	if !trial {
		result["optimization"] = Object{"default_seconds": 1800, "starts": "after_approval", "includes_preparation": false, "separate_plan_required": true}
	}
	if sample != nil {
		result["sample"] = sample
		if sample["passed"] != true {
			result["issues"] = []Object{Issue("VALIDATION_FAILED", sample["id"].(string), "Check the failed step and expected scores.")}
			result["next_action"] = "resolve_issues"
			return result, 1
		}
		if trial {
			result["next_action"], result["next_command"] = "confirm_trial", append(prefix, "try", sample["id"].(string))
		} else {
			result["next_action"], result["next_command"] = "test_evaluation", append(prefix, "plan", "--test")
		}
		return result, 0
	}
	if report.Reason != "" {
		messages := map[string]string{"VALIDATION_REQUIRED": "Run hb-host plan --test.", "VALIDATION_INCOMPLETE": "Validation is in progress or was interrupted. Check the original process and remaining time before retrying --test.", "VALIDATION_COVERAGE": "Include a sample for every distinct verifier.", "VALIDATION_FAILED": "Check the failed step and expected scores.", "VALIDATION_DAMAGED": "Validation evidence is incomplete or damaged. Run hb-host plan --test."}
		result["issues"] = []Object{Issue(report.Reason, "evaluation", messages[report.Reason])}
		result["next_action"] = "test_evaluation"
		if trial {
			result["next_command"] = append(prefix, "plan", "--test-one", p.Project.Tasks.Practice[0])
		} else {
			result["next_command"] = append(prefix, "plan", "--test")
		}
		if report.Reason == "VALIDATION_REQUIRED" {
			return result, 0
		}
		return result, 1
	}
	result["ready"], result["next_action"] = true, "confirm_plan"
	result["launch_ready"] = len(result["launch_issues"].([]Object)) == 0 && !trial
	if result["launch_ready"] == true {
		result["next_action"], result["next_command"] = "preview_optimization", append(prefix, "--json", "optimize")
	}
	return result, 0
}
