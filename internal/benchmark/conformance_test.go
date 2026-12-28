package benchmark

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func asInfra(err error, target **InfraError) bool { return errors.As(err, target) }

// withScripts copies the fixture and replaces the scorer and/or oracle.
func withScripts(t *testing.T, f fixture, score, official string) fixture {
	t.Helper()
	g := copyFixture(t, f)
	if score != "" {
		writeFile(t, filepath.Join(g.adapter, "score"), score, 0o755)
	}
	if official != "" {
		writeFile(t, filepath.Join(g.adapter, "official"), official, 0o755)
	}
	return g
}

func checkPack(t *testing.T, p *Pack, proofs string) *ConformanceReport {
	t.Helper()
	r, err := CheckConformance(context.Background(), p, ConformanceOptions{ProofDir: proofs, Timeout: 20 * time.Second})
	if err != nil {
		t.Fatalf("CheckConformance: %v", err)
	}
	return r
}

func TestConformanceIndependentOracle(t *testing.T) {
	f := newFixture(t)
	proofs := filepath.Join(tempDir(t), "proofs")

	t.Run("matching oracle verifies", func(t *testing.T) {
		p := preparePack(t, f)
		r := checkPack(t, p, proofs)
		if r.Status != ConformanceVerified || !r.InfraOK {
			t.Fatalf("want verified, got %s: %+v", r.Status, r.Samples)
		}
		kinds := map[string]bool{}
		for _, s := range r.Samples {
			kinds[s.Kind] = true
			if s.Task == "t1" && s.Kind == "reference" && (s.Score == nil || *s.Score != 1) {
				t.Errorf("reference score %v", s.Score)
			}
			if s.Task == "t1" && s.Kind == "wrong" && (s.Score == nil || *s.Score != 0) {
				t.Errorf("wrong score %v", s.Score)
			}
			if s.Task == reservedID {
				t.Error("conformance must not touch reserved tasks by default")
			}
		}
		for _, k := range []string{"reference", "wrong", "nop", "replay"} {
			if !kinds[k] {
				t.Errorf("missing %s sample", k)
			}
		}
		if r.ProofKey == "" || r.Coverage.Total == 0 || r.Coverage.Covered != r.Coverage.Total {
			t.Fatalf("bad report %+v", r)
		}
		if _, err := os.Stat(filepath.Join(proofs, r.ProofKey+".json")); err != nil {
			t.Fatal("proof record not stored")
		}
		if got, err := VerifyProof(proofs, p, ConformanceOptions{}); err != nil || got.ProofKey != r.ProofKey {
			t.Fatalf("VerifyProof: %v", err)
		}
		if _, err := VerifyProof(proofs, p, ConformanceOptions{Environment: map[string]string{"env-a": "sha256:other"}}); err == nil {
			t.Fatal("changed environment identity reused proof")
		}
	})

	t.Run("wrong cwd mismatches despite equal score", func(t *testing.T) {
		official := strings.Replace(fixtureScore, `"cwd":"%s"`, `"cwd":"/elsewhere%s"`, 1)
		p := preparePack(t, withScripts(t, f, "", official))
		r := checkPack(t, p, proofs)
		if r.Status != ConformanceMismatch || !hasDiff(r, "cwd") {
			t.Fatalf("want cwd mismatch, got %s %+v", r.Status, r.Samples)
		}
	})

	t.Run("service order mismatches", func(t *testing.T) {
		official := strings.Replace(fixtureScore,
			`[{"name":"build","argv":["make"],"exit_code":0},{"name":"test","argv":["make","test"],"exit_code":0}]`,
			`[{"name":"test","argv":["make","test"],"exit_code":0},{"name":"build","argv":["make"],"exit_code":0}]`, 1)
		p := preparePack(t, withScripts(t, f, "", official))
		r := checkPack(t, p, proofs)
		if r.Status != ConformanceMismatch || !hasDiff(r, "services") {
			t.Fatalf("want service mismatch, got %s %+v", r.Status, r.Samples)
		}
	})

	t.Run("scorer crash and bad json are infra errors", func(t *testing.T) {
		for name, score := range map[string]string{
			"crash":    "#!/bin/sh\ncat >/dev/null\necho boom >&2\nexit 2\n",
			"trailing": "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":1}{}'\n",
			"dupkey":   "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":1,\"score\":0}'\n",
		} {
			p := preparePack(t, withScripts(t, f, score, ""))
			r := checkPack(t, p, proofs)
			if r.InfraOK || r.Status == ConformanceVerified {
				t.Errorf("%s: want infra failure, got %s", name, r.Status)
			}
			for _, s := range r.Samples {
				if s.Status != SampleInfraError || s.Score != nil {
					t.Errorf("%s: sample %s/%s status=%s score=%v; crash must never be 0", name, s.Task, s.Kind, s.Status, s.Score)
				}
			}
			g, err := ScoreSubmission(context.Background(), p, "t1", emptySubmission(t, p, "t1"), filepath.Join(tempDir(t), "out"), GradeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if g.InfraOK || g.RawScore != nil || g.GradeStatus != GradeInfraError {
				t.Errorf("%s: grade %+v", name, g)
			}
		}
	})

	t.Run("missing evidence blocks verified", func(t *testing.T) {
		g := copyFixture(t, f)
		flipByte(t, filepath.Join(g.source, "catalog.json"), `,"wrong":"checks/t2/wrong"`, ``)
		if r := checkPack(t, preparePack(t, g), ""); r.Status != ConformanceUnverified || r.Coverage.Covered != 1 {
			t.Fatalf("missing wrong sample: %s %+v", r.Status, r.Coverage)
		}
		g = copyFixture(t, f)
		flipByte(t, filepath.Join(g.source, "catalog.json"), `"env-a":{"profile":"plain"}`, `"env-a":{"profile":"plain"},"env-b":{"profile":"other"}`)
		flipByte(t, filepath.Join(g.source, "catalog.json"), `"private":"private/hidden-alpha","environment":"env-a"`, `"private":"private/hidden-alpha","environment":"env-b"`)
		r := checkPack(t, preparePack(t, g), "")
		if r.Status != ConformanceUnverified || r.Coverage.Environments != 2 || r.Coverage.CoveredEnvironments != 1 {
			t.Fatalf("uncovered environment: %s %+v", r.Status, r.Coverage)
		}
	})

	t.Run("only declared temp prefixes normalize", func(t *testing.T) {
		// Both paths report a per-process judge directory; it differs per run.
		withJudge := strings.Replace(fixtureScore, `"cwd":"%s"`, `"cwd":"%s","entrypoint":"/tmp/judge-'$$'/run"`, 1)
		g := withScripts(t, f, withJudge, withJudge)
		if r := checkPack(t, preparePack(t, g), ""); r.Status != ConformanceMismatch || !hasDiff(r, "entrypoint") {
			t.Fatalf("undeclared temp path normalized: %s", r.Status)
		}
		flipByte(t, filepath.Join(g.adapter, "adapter.toml"), "[commands]", "[conformance]\ntemp_prefixes = [\"/tmp/judge-\"]\n[commands]")
		if r := checkPack(t, preparePack(t, g), ""); r.Status != ConformanceVerified {
			t.Fatalf("declared temp prefix not normalized: %s %+v", r.Status, r.Samples)
		}
		// Container prefixes rewrite only services[].container, whole names.
		withBox := strings.Replace(withJudge, `{"name":"build",`, `{"name":"build","container":"hb-box-'$$'",`, 1)
		g2 := withScripts(t, f, withBox, withBox)
		flipByte(t, filepath.Join(g2.adapter, "adapter.toml"), "[commands]", "[conformance]\ntemp_prefixes = [\"/tmp/judge-\"]\n[commands]")
		if r := checkPack(t, preparePack(t, g2), ""); r.Status != ConformanceMismatch || !hasDiff(r, "services[0") {
			t.Fatalf("undeclared container name normalized: %s", r.Status)
		}
		flipByte(t, filepath.Join(g2.adapter, "adapter.toml"), "[commands]", "container_prefixes = [\"hb-box-\"]\n[commands]")
		if r := checkPack(t, preparePack(t, g2), ""); r.Status != ConformanceVerified {
			t.Fatalf("declared container prefix not normalized: %s %+v", r.Status, r.Samples)
		}
		// The declared prefix cannot hide a different cwd.
		wrongCwd := strings.Replace(withJudge, `"cwd":"%s"`, `"cwd":"/tmp/judge-x%s"`, 1)
		writeFile(t, filepath.Join(g.adapter, "official"), wrongCwd, 0o755)
		if r := checkPack(t, preparePack(t, g), ""); r.Status != ConformanceMismatch || !hasDiff(r, "cwd") {
			t.Fatalf("temp prefix hid a cwd change: %s", r.Status)
		}
	})

	t.Run("one byte input change invalidates proof", func(t *testing.T) {
		p := preparePack(t, f)
		r := checkPack(t, p, proofs)
		for name, mutate := range map[string]func(g fixture){
			"oracle": func(g fixture) { flipByte(t, filepath.Join(g.adapter, "official"), "score=0", "score=00") },
			"adapter": func(g fixture) {
				flipByte(t, filepath.Join(g.adapter, "adapter.toml"), `revision = "r1"`, `revision = "r2"`)
			},
			"pack": func(g fixture) { flipByte(t, filepath.Join(g.source, "tasks", "t2", "instruction.md"), "t2", "t3") },
		} {
			g := copyFixture(t, f)
			mutate(g)
			q := preparePack(t, g)
			key, err := ProofKey(q, ConformanceOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if key == r.ProofKey {
				t.Errorf("%s: proof key unchanged", name)
			}
			if _, err := VerifyProof(proofs, q, ConformanceOptions{}); err == nil {
				t.Errorf("%s: stale proof accepted", name)
			}
		}
	})
}

func hasDiff(r *ConformanceReport, field string) bool {
	for _, s := range r.Samples {
		for _, d := range s.Diffs {
			if strings.HasPrefix(d, field) {
				return true
			}
		}
	}
	return false
}

func emptySubmission(t *testing.T, p *Pack, task string) string {
	t.Helper()
	paths, err := p.TaskPaths(task)
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := p.BaselineHash(task)
	dest := filepath.Join(tempDir(t), "sub")
	if _, err := Capture(paths.Workspace, paths.Workspace, dest, p.Manifest.Submission, hash); err != nil {
		t.Fatal(err)
	}
	return dest
}

func TestScoreSubmissionGrade(t *testing.T) {
	p := preparePack(t, newFixture(t))
	paths, _ := p.TaskPaths("t1")
	hash, _ := p.BaselineHash("t1")
	work := filepath.Join(tempDir(t), "work")
	os.CopyFS(work, os.DirFS(paths.Workspace))
	writeFile(t, filepath.Join(work, "answer.txt"), "42\n", 0o644)
	sub := filepath.Join(tempDir(t), "sub")
	if _, err := Capture(paths.Workspace, work, sub, p.Manifest.Submission, hash); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(tempDir(t), "out")
	g, err := ScoreSubmission(context.Background(), p, "t1", sub, out, GradeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !g.InfraOK || g.RawScore == nil || *g.RawScore != 1 || g.Validity != ValidityValid || g.GradeStatus != GradeGraded ||
		len(g.Evidence) != 1 || g.JudgeHash == "" || g.SubmissionHash == "" {
		t.Fatalf("grade %+v", g)
	}
	q := preparePack(t, func() fixture {
		h := copyFixture(t, newFixture(t))
		flipByte(t, filepath.Join(h.source, "private", "t1", "expected.txt"), "42", "43")
		return h
	}())
	for task, same := range map[string]bool{"t1": false, "t2": true} {
		a, _ := JudgeHash(p, task, "score")
		b, _ := JudgeHash(q, task, "score")
		if (a == b) != same {
			t.Errorf("judge hash of %s: same=%v want %v", task, a == b, same)
		}
	}
	if ok, _ := g.Success(p.Manifest.Score); !ok {
		t.Fatal("pass_at not reached")
	}
	loaded, err := ReadGrade(filepath.Join(out, "score", "evidence.json"))
	if err != nil || loaded.JudgeHash != g.JudgeHash {
		t.Fatalf("ReadGrade: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "score", "output", "result.txt")); err != nil {
		t.Fatal("evidence not kept under output")
	}
}

func TestCallCommandInfra(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-should-not-leak")
	t.Setenv("ANTHROPIC_API_KEY", "should-not-leak")
	run := func(script string, timeout time.Duration) (*CallResult, error) {
		dir := fixtureAdapter(t, tempDir(t))
		writeFile(t, filepath.Join(dir, "score"), script, 0o755)
		m, err := LoadManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		return m.CallCommand(context.Background(), "score", map[string]any{"task_id": "t1"}, CallOptions{Timeout: timeout})
	}
	ok := "#!/bin/sh\ncat >/dev/null\n[ -z \"$OPENAI_API_KEY$ANTHROPIC_API_KEY\" ] || exit 9\n[ -f adapter.toml ] || exit 8\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":0.5}'\n"
	if r, err := run(ok, 5*time.Second); err != nil || r.Output["score"] == nil {
		t.Fatalf("clean call failed (credential leak?): %v", err)
	}
	bad := map[string]string{
		"nonzero":     "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":1}'\nexit 1\n",
		"no json":     "#!/bin/sh\ncat >/dev/null\necho hello\n",
		"trailing":    "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":1} {}'\n",
		"duplicate":   "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"schema\":1,\"status\":\"scored\",\"score\":1}'\n",
		"infinite":    "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":1e999}'\n",
		"out of band": "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":1.5}'\n",
		"escape":      "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":1,\"evidence\":[\"../x\"]}'\n",
		"schema":      "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":2,\"status\":\"scored\",\"score\":1}'\n",
		"self infra":  "#!/bin/sh\ncat >/dev/null\nprintf '{\"schema\":1,\"status\":\"scored\",\"score\":1,\"infra_ok\":true}'\n",
	}
	for name, script := range bad {
		_, err := run(script, 5*time.Second)
		var infra *InfraError
		if !asInfra(err, &infra) || infra.InfraOK() {
			t.Errorf("%s: want InfraError, got %v", name, err)
		}
	}
	start := time.Now()
	_, err := run("#!/bin/sh\ncat >/dev/null\nexec yes\n", 20*time.Second)
	var flood *InfraError
	if !asInfra(err, &flood) || flood.Code != "STDOUT" || time.Since(start) > 10*time.Second {
		t.Fatalf("stdout flood not bounded: %v", err)
	}
	pidFile := filepath.Join(tempDir(t), "child.pid")
	start = time.Now()
	_, err = run("#!/bin/sh\ncat >/dev/null\nsleep 30 &\necho $! > "+pidFile+"\nsleep 30\n", 300*time.Millisecond)
	var infra *InfraError
	if !asInfra(err, &infra) || !infra.TimedOut || time.Since(start) > 10*time.Second {
		t.Fatalf("timeout not enforced: %v", err)
	}
	raw, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if pid <= 0 {
		t.Fatal("child pid missing")
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatal("background child survived process-group kill")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
