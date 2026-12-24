package workflow

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"harness-builder/internal/ledger"
)

func record(t *testing.T, c Config, kind, raw string) {
	t.Helper()
	if _, err := ledger.Append(c.Ledger, []ledger.Entry{{Kind: kind, Data: json.RawMessage(raw)}}); err != nil {
		t.Fatal(err)
	}
}

func TestPracticeBaselineIsExplicit(t *testing.T) {
	for _, target := range []string{"develop", "deliver", "exam", "baseline"} {
		t.Run(target, func(t *testing.T) {
			c := Config{Ledger: t.TempDir(), Target: target, Bounded: true}
			record(t, c, "scenario", `{}`)
			var steps []string
			err := Run(c, func(a Action) (Response, error) {
				steps = append(steps, a.Op)
				return Response{OK: true, Exhausted: "budget"}, nil
			})
			want := "check skip_baseline materials develop summarize finish"
			if target == "baseline" {
				want = "check baseline finish"
			}
			if err != nil || strings.Join(steps, " ") != want {
				t.Fatal(steps, err)
			}
		})
	}
}

func TestResumeExam(t *testing.T) {
	for _, open := range []bool{true, false} {
		c := Config{Ledger: t.TempDir(), Target: "exam"}
		record(t, c, "exam_started", `{"exam":"x1"}`)
		record(t, c, "exam_closed", `{"exam":"x1"}`)
		want := "skip_exam"
		if open {
			record(t, c, "exam_started", `{"exam":"x2"}`)
			want = "exam"
		}
		var steps []string
		err := Run(c, func(a Action) (Response, error) { steps = append(steps, a.Op); return Response{}, nil })
		if err != nil || strings.Join(steps, " ") != "skip_check skip_baseline skip_development publish "+want+" finish" {
			t.Fatal(steps, err)
		}
	}
}

func TestInvalidDeliveryBound(t *testing.T) {
	c := Config{Ledger: t.TempDir(), Target: "deliver", Reruns: 1}
	record(t, c, "dev_session_started", `{}`)
	record(t, c, "delivery_designated", `{"version":"v1"}`)
	checks := 0
	for range 2 {
		var last Action
		err := Run(c, func(a Action) (Response, error) {
			last = a
			if a.Op == "delivery" {
				checks++
				if checks > 2 {
					t.Fatal("new retry budget")
				}
				record(t, c, "delivery_checked", `{"version":"v1","designation":1,"outcome":"invalid"}`)
				return Response{Outcome: "invalid"}, nil
			}
			return Response{}, nil
		})
		if err != nil || checks != 2 || last.Stopped != "deliver" {
			t.Fatal(last, checks, err)
		}
	}
}

func TestResearchFallback(t *testing.T) {
	c := Config{Ledger: t.TempDir(), Target: "deliver", Bounded: true, Research: true}
	record(t, c, "check_finished", `{"ok":true}`)
	record(t, c, "baseline_imported", `{"runs":{"p1":"r0001","p2":"r0002"}}`)
	var steps []string
	err := Run(c, func(a Action) (Response, error) {
		steps = append(steps, a.Op)
		if len(steps) > 12 {
			t.Fatal("loop")
		}
		switch a.Op {
		case "reuse":
			if a.Reused != 2 {
				t.Fatal(a)
			}
		case "develop":
			return Response{Exhausted: "budget"}, nil
		case "fallback":
			record(t, c, "delivery_designated", `{"version":"v2"}`)
			return Response{OK: true}, nil
		case "delivery":
			record(t, c, "delivery_checked", `{"version":"v2","designation":2,"outcome":"passed"}`)
			return Response{Outcome: "passed"}, nil
		}
		return Response{}, nil
	})
	if err != nil || strings.Join(steps, " ") != "skip_check reuse materials develop fallback delivery summarize finish" {
		t.Fatal(steps, err)
	}
}

func TestLostActionStops(t *testing.T) {
	c := Config{Ledger: t.TempDir(), Target: "baseline"}
	record(t, c, "scenario", `{}`)
	lost := errors.New("lost connection")
	err := Run(c, func(a Action) (Response, error) {
		if a.Op != "check" {
			t.Fatal(a)
		}
		return Response{}, lost
	})
	if !errors.Is(err, lost) {
		t.Fatal(err)
	}
}
