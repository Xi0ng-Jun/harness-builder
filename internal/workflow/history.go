// Package workflow chooses the next authorized phase from verified events.
package workflow

import (
	"encoding/json"
	"errors"

	"harness-builder/internal/ledger"
)

type history struct {
	developing, examined, checked, accepted, failed bool
	imported                                        *int
	version                                         string
	designation, invalid                            int
	open                                            map[string]bool
}

func load(dir string) (history, error) {
	h := history{designation: -1, open: map[string]bool{}}
	_, err := ledger.Read(dir, func(r ledger.Record) error {
		switch r.Kind {
		case "dev_session_started":
			h.developing = true
		case "check_finished":
			var data struct{ OK bool }
			if err := json.Unmarshal(r.Data, &data); err != nil {
				return err
			}
			h.checked = data.OK
		case "baseline_imported":
			var data struct{ Runs map[string]string }
			if err := json.Unmarshal(r.Data, &data); err != nil {
				return err
			}
			if data.Runs == nil {
				return errors.New("missing imported baseline runs")
			}
			n := len(data.Runs)
			h.imported = &n
		case "exam_started", "exam_finished", "exam_closed":
			var data struct{ Exam string }
			if err := json.Unmarshal(r.Data, &data); err != nil {
				return err
			}
			if data.Exam == "" {
				return errors.New("missing exam ID")
			}
			if r.Kind == "exam_started" {
				h.examined = true
				h.open[data.Exam] = true
			} else {
				if !h.open[data.Exam] {
					return errors.New("missing open exam")
				}
				delete(h.open, data.Exam)
			}
		case "delivery_designated":
			var data struct{ Version string }
			if err := json.Unmarshal(r.Data, &data); err != nil {
				return err
			}
			if data.Version == "" {
				return errors.New("missing delivery version")
			}
			h.designation, h.version, h.invalid, h.accepted, h.failed = r.Seq, data.Version, 0, false, false
		case "delivery_checked":
			var data struct {
				Version, Outcome string
				Designation      *int
			}
			if err := json.Unmarshal(r.Data, &data); err != nil {
				return err
			}
			h.accepted = h.designation >= 0 && data.Outcome == "passed" && data.Version == h.version
			if data.Designation != nil && *data.Designation == h.designation {
				h.failed = data.Outcome == "failed"
				if data.Outcome == "invalid" {
					h.invalid++
				}
			}
		}
		return nil
	})
	return h, err
}

func (h history) pending() bool { return h.designation >= 0 && !h.failed && !h.accepted }
