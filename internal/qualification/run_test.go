package qualification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type testRunner struct {
	executed []string
	stopAt   string
	recheck  error
}

func (*testRunner) Prepare(context.Context, string) error { return nil }
func (r *testRunner) Recheck(context.Context) error       { return r.recheck }
func (r *testRunner) Execute(_ context.Context, dest string, _ int, id string) error {
	if r.stopAt == id {
		return context.Canceled
	}
	r.executed = append(r.executed, id)
	dir := filepath.Join(dest, id)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	return write(filepath.Join(dir, "result.json"), object{"reference": 1, "nop": 0, "wrong": 0, "replay": 1, "product": "ok", "passed": true})
}

func session(t *testing.T) Session {
	t.Helper()
	sample := object{"score": json.Number("1"), "wrong_score": json.Number("0"), "empty_score": json.Number("0"), "wrong": "hash"}
	return Session{Resume: true, Request: Request{Root: filepath.Join(t.TempDir(), "task-check"), Order: []string{"p", "q", "e"}, Tasks: []string{"p", "q", "e"}, Sides: map[string]string{"p": "practice", "q": "practice", "e": "exam"}, Verifiers: map[string]string{"p": "a", "q": "b", "e": "c"}, Binding: object{"evaluation": "original", "checks": object{"p": sample, "q": sample, "e": sample}}}}
}

func TestResumeSession(t *testing.T) {
	for _, mode := range []string{"resume", "tamper", "changed-plan"} {
		t.Run(mode, func(t *testing.T) {
			s := session(t)
			ctx := context.Background()
			first := &testRunner{stopAt: "e"}
			if _, err := s.Run(ctx, first); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			partial := s.Read()
			if partial.Reason != "VALIDATION_INCOMPLETE" || partial.Report["reported"] != 2 {
				t.Fatal(partial)
			}
			want := []string{"e"}
			switch mode {
			case "tamper":
				dest := partial.Report["directory"].(string)
				save(t, filepath.Join(dest, "q", "result.json"), object{"passed": true})
				want = s.Order
			case "changed-plan":
				s.Binding["evaluation"] = "other"
				want = s.Order
			}
			second := &testRunner{}
			if _, err := s.Run(ctx, second); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(second.executed, want) {
				t.Fatal(second.executed)
			}
			result := s.Read()
			if result.Reason != "" {
				t.Fatal(result)
			}
			if _, ok := result.Report["resumed"]; ok != (mode == "resume") {
				t.Fatal(result)
			}
		})
	}
}

func TestOnlyAndRecheck(t *testing.T) {
	s := session(t)
	ctx := context.Background()
	r := &testRunner{}
	s.Only = "e"
	if _, err := s.Run(ctx, r); err == nil || directory(s.Root) {
		t.Fatal("exam was selected for sample check")
	}
	s.Only = "q"
	row, err := s.Run(ctx, r)
	if err != nil || row["id"] != "q" || s.Read().Reason != "VALIDATION_INCOMPLETE" {
		t.Fatal(row, err)
	}
	s.Only = ""
	r.recheck = errors.New("source changed")
	if _, err = s.Run(ctx, r); !errors.Is(err, r.recheck) || s.Read().Reason != "VALIDATION_INCOMPLETE" {
		t.Fatal(err)
	}
	r.recheck = nil
	if _, err = s.Run(ctx, r); err != nil || s.Read().Reason != "" {
		t.Fatal(err)
	}
	s.Only = "q"
	row, err = s.Run(ctx, r)
	if err != nil || row["passed"] != true || !slices.Equal(r.executed, []string{"q", "p", "e"}) {
		t.Fatal(err, r.executed)
	}
}

func TestLockAndDisconnect(t *testing.T) {
	s := session(t)
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	input := append(raw, '\n')
	out := new(bytes.Buffer)
	guard, err := lock(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	err = RunControl(bytes.NewReader(input), out)
	guard.Close()
	if err != nil || !bytes.Contains(out.Bytes(), []byte(`"busy"`)) {
		t.Fatal(out, err)
	}
	if err = RunControl(bytes.NewReader(input), io.Discard); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if s.Read().Reason != "VALIDATION_INCOMPLETE" {
		t.Fatal(s.Read())
	}
	if _, err = s.Run(context.Background(), &testRunner{}); err != nil {
		t.Fatal(err)
	}
}

func TestRefuseLinkedLock(t *testing.T) {
	s := session(t)
	if err := os.Mkdir(s.Root, 0700); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(s.Root, "original")
	if err := os.WriteFile(original, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(original, filepath.Join(s.Root, "qualification.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(context.Background(), &testRunner{}); err == nil {
		t.Fatal("linked lock accepted")
	}
	raw, err := os.ReadFile(original)
	if err != nil || string(raw) != "keep" {
		t.Fatal(string(raw), err)
	}
}
