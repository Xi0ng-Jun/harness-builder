package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
)

type Config struct {
	Ledger   string `json:"ledger"`
	Target   string `json:"target"`
	Bounded  bool   `json:"bounded"`
	Research bool   `json:"research"`
	Reruns   int    `json:"reruns"`
}

type Action struct {
	Op      string `json:"op"`
	Version string `json:"version,omitempty"`
	Reused  int    `json:"reused,omitempty"`
	Stopped string `json:"stopped,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type Response struct {
	OK         bool   `json:"ok"`
	Check      string `json:"check"`
	Outcome    string `json:"outcome"`
	Exhausted  string `json:"exhausted"`
	Session    string `json:"session"`
	TimedOut   bool   `json:"timed_out"`
	RolledBack bool   `json:"rolled_back"`
	Requests   int    `json:"requests"`
}

type Execute func(Action) (Response, error)

func Run(c Config, execute Execute) error {
	if !filepath.IsAbs(c.Ledger) || c.Reruns < 0 {
		return errors.New("invalid workflow configuration")
	}
	switch c.Target {
	case "baseline", "develop", "deliver", "exam":
	default:
		return errors.New("unknown workflow target")
	}
	do := func(op string) error { _, err := execute(Action{Op: op}); return err }
	finish := func(stage, why string) error {
		_, err := execute(Action{Op: "finish", Stopped: stage, Reason: why})
		return err
	}
	h, err := load(c.Ledger)
	if err != nil {
		return err
	}
	if h.developing || h.examined || h.checked {
		err = do("skip_check")
	} else {
		res, e := execute(Action{Op: "check"})
		if e != nil {
			return e
		}
		if !res.OK {
			return finish("check", fmt.Sprintf("access check %s failed", res.Check))
		}
	}
	if err != nil {
		return err
	}
	switch {
	case h.developing || h.examined:
		err = do("skip_baseline")
	case h.imported != nil:
		_, err = execute(Action{Op: "reuse", Reused: *h.imported})
	case c.Target == "baseline":
		err = do("baseline")
	default:
		err = do("skip_baseline")
	}
	if err != nil {
		return err
	}
	if c.Target == "baseline" {
		return finish("", "")
	}
	if h.examined || h.accepted {
		if err = do("skip_development"); err != nil {
			return err
		}
	} else {
		if err = do("materials"); err != nil {
			return err
		}
		stopped, why, e := develop(c, execute)
		if e != nil {
			return e
		}
		if err = do("summarize"); err != nil {
			return err
		}
		if stopped != "" {
			return finish(stopped, why)
		}
	}
	if c.Target == "exam" {
		if err = do("publish"); err != nil {
			return err
		}
		h, err = load(c.Ledger)
		if err != nil {
			return err
		}
		if h.examined && len(h.open) == 0 {
			err = do("skip_exam")
		} else {
			err = do("exam")
		}
		if err != nil {
			return err
		}
	}
	return finish("", "")
}

func develop(c Config, execute Execute) (string, string, error) {
	const noFallback = "; no eligible nomination or fallback, exam not started"
	for {
		h, err := load(c.Ledger)
		if err != nil {
			return "", "", err
		}
		if h.accepted || h.pending() && c.Target == "develop" {
			return "", "", nil
		}
		if h.pending() {
			if h.invalid > c.Reruns {
				return "deliver", fmt.Sprintf("delivery check %s returned invalid %d time(s)", h.version, h.invalid), nil
			}
			res, err := execute(Action{Op: "delivery", Version: h.version})
			if err != nil {
				return "", "", err
			}
			next, err := load(c.Ledger)
			if err != nil {
				return "", "", err
			}
			if next.designation != h.designation {
				return "", "", errors.New("delivery designation changed during check")
			}
			switch res.Outcome {
			case "passed":
				if !next.accepted {
					return "", "", errors.New("delivery acceptance not recorded")
				}
				return "", "", nil
			case "invalid", "failed":
				// A retry must be justified by a durable check for this nomination.
				if res.Outcome == "invalid" && next.invalid <= h.invalid || res.Outcome == "failed" && !next.failed {
					return "", "", errors.New("delivery outcome not recorded")
				}
			default:
				return "", "", errors.New("invalid delivery response")
			}
			continue
		}
		if !c.Bounded {
			return "develop", "development has neither dev_seconds nor dev_budget limits", nil
		}
		res, err := execute(Action{Op: "develop"})
		if err != nil {
			return "", "", err
		}
		reason := res.Exhausted
		if reason == "" {
			if res.Session == "" {
				return "", "", errors.New("missing development session")
			}
			if c.Research {
				next, err := load(c.Ledger)
				if err != nil {
					return "", "", err
				}
				if next.pending() {
					continue
				}
				if res.RolledBack {
					if _, err = execute(Action{Op: "rollback"}); err != nil {
						return "", "", err
					}
					continue
				}
			}
			if res.TimedOut {
				reason = fmt.Sprintf("development session %s timed out", res.Session)
			} else if res.Requests == 0 {
				return "develop", fmt.Sprintf("development session %s made zero model requests", res.Session), nil
			} else {
				continue
			}
		}
		if c.Research {
			fallback, err := execute(Action{Op: "fallback"})
			if err != nil {
				return "", "", err
			}
			if fallback.OK {
				continue
			}
			reason += noFallback
		}
		return "develop", reason, nil
	}
}

// Control delegates only phase execution. The parent owns the experiment lock,
// enforces the deadline and aborts the session on any failed exchange.
func Control(in io.Reader, out io.Writer) error {
	d := json.NewDecoder(in)
	d.DisallowUnknownFields()
	enc := json.NewEncoder(out)
	var cfg Config
	if err := d.Decode(&cfg); err != nil {
		return err
	}
	return Run(cfg, func(a Action) (Response, error) {
		var res Response
		if err := enc.Encode(a); err != nil {
			return res, err
		}
		if a.Op == "finish" {
			return res, nil
		}
		err := d.Decode(&res)
		return res, err
	})
}
