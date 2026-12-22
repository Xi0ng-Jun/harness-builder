package experiment

import (
	"errors"
	"strings"

	"harness-builder/internal/workflow"
)

// bounded reports whether development has a time or budget limit; the
// original engine refuses unattended development without one.
func (r *Runtime) bounded() bool {
	limits := r.Plan.Inputs["limits"].(Object)
	if _, ok := limits["dev_seconds"].(float64); ok {
		return true
	}
	budget, _ := limits["dev_budget"].(Object)
	return len(budget) > 0
}

// ErrSessionRefused reports why no development session may start.
var ErrSessionRefused = errors.New("SESSION_REFUSED")

// DevelopSession runs one development session, like the original standalone
// `develop`. It refuses when time or budget is used up or an exam started.
func (r *Runtime) DevelopSession() (Object, error) {
	if err := r.activity("development session"); err != nil {
		return nil, err
	}
	reply, err := r.develop()
	if err != nil {
		return nil, err
	}
	if reply.Exhausted != "" {
		return nil, errors.Join(ErrSessionRefused, errors.New(reply.Exhausted))
	}
	var record Object
	err = r.history(func(kind string, _ int, d Object) error {
		if kind == "dev_session_finished" && d["session"] == reply.Session {
			record = d
		}
		return nil
	})
	if err == nil && record == nil {
		err = errors.New("missing development session record")
	}
	return record, err
}

// DeliverOnce checks the current nomination once, like the original
// standalone `deliver`. Without a nomination nothing is checked.
func (r *Runtime) DeliverOnce(task string) (Object, error) {
	if err := r.activity("delivery check"); err != nil {
		return nil, err
	}
	var version string
	var record Object
	err := r.history(func(kind string, _ int, d Object) error {
		switch kind {
		case "delivery_designated":
			version, _ = d["version"].(string)
		case "exam_started":
			return errors.New("an exam has been started in this state directory")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if version == "" {
		return nil, errors.New("DELIVERY_REFUSED: no version has been delivered; the developer must nominate one with hb deliver")
	}
	if _, err = r.deliveryTask(version, task); err != nil {
		return nil, err
	}
	err = r.history(func(kind string, _ int, d Object) error {
		if kind == "delivery_checked" {
			record = d
		}
		return nil
	})
	if err == nil && (record == nil || record["version"] != version) {
		err = errors.New("delivery outcome not recorded")
	}
	return record, err
}

// WorkflowStep runs one named controller stage for the standalone commands.
func (r *Runtime) workflowFinished(target string, reached bool, stopped, reason string) error {
	result := Object{"target": target, "reached": reached, "stopped_at": nil, "reason": nil}
	if stopped != "" {
		result["stopped_at"], result["reason"] = stopped, reason
	}
	return r.append(event{"workflow_finished", result})
}

var _ = workflow.Response{}
var _ = strings.TrimSpace
