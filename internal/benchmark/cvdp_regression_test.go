package benchmark

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/exam"
)

func TestCVDPBugClassRegressions(t *testing.T) {
	cases := []struct {
		name     string
		wantDiff string
	}{
		{name: "cwd_mismatch", wantDiff: "cwd"},
		{name: "service_order", wantDiff: "services"},
		{name: "shared_build_dir", wantDiff: "score"},
		{name: "exit_vs_log_mismatch", wantDiff: "score"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fdir := filepath.Join("testdata", "cvdp", tc.name)
			if _, err := LoadManifest(filepath.Join(fdir, "adapter")); err != nil {
				t.Fatalf("LoadManifest(%s): %v", tc.name, err)
			}
			p, err := Prepare(context.Background(), filepath.Join(fdir, "adapter"), filepath.Join(fdir, "data"), filepath.Join(tempDir(t), "pack"), PrepareOptions{
				Timeout: 30 * time.Second,
			})
			if err != nil {
				t.Fatalf("Prepare(%s): %v", tc.name, err)
			}
			rep, err := CheckConformance(context.Background(), p, ConformanceOptions{Timeout: 30 * time.Second})
			if err != nil {
				t.Fatalf("CheckConformance(%s): %v", tc.name, err)
			}
			if !rep.InfraOK || rep.Status != ConformanceMismatch || !hasDiff(rep, tc.wantDiff) {
				t.Fatalf("%s: want ConformanceMismatch containing %q, got status=%s infra_ok=%v samples=%+v",
					tc.name, tc.wantDiff, rep.Status, rep.InfraOK, rep.Samples)
			}
		})
	}
}

func TestCVDPStage15ScheduleImport(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for stage15_to_schedule.py")
	}
	converter, err := filepath.Abs(filepath.Join("testdata", "cvdp", "stage15_to_schedule.py"))
	if err != nil {
		t.Fatal(err)
	}
	synthCSV, err := filepath.Abs(filepath.Join("testdata", "cvdp", "synthetic_stage15_pairs.csv"))
	if err != nil {
		t.Fatal(err)
	}
	sources := []struct {
		name string
		path string
	}{
		{name: "synthetic_68", path: synthCSV},
	}

	if err := exec.Command("git", "cat-file", "-e", "2b5abf4:tools/stage15/stage15-pairs.csv").Run(); err == nil {
		out, gerr := exec.Command("git", "show", "2b5abf4:tools/stage15/stage15-pairs.csv").Output()
		if gerr != nil {
			t.Fatalf("git show 2b5abf4 stage15-pairs.csv: %v", gerr)
		}
		tmpCSV := filepath.Join(t.TempDir(), "stage15-pairs.csv")
		if err := os.WriteFile(tmpCSV, out, 0o600); err != nil {
			t.Fatal(err)
		}
		sources = append(sources, struct{ name, path string }{name: "git_2b5abf4_stage15", path: tmpCSV})
	}

	for _, src := range sources {
		t.Run(src.name, func(t *testing.T) {
			td := t.TempDir()
			specFile := filepath.Join(td, "spec.json")
			blocksFile := filepath.Join(td, "blocks.json")
			cmd := exec.Command("python3", "-B", converter, src.path, "--spec-out", specFile, "--out", blocksFile)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("stage15_to_schedule.py(%s): %v\n%s", src.name, err, out)
			}
			rawSpec, err := os.ReadFile(specFile)
			if err != nil {
				t.Fatal(err)
			}
			var spec exam.Spec
			if err := json.Unmarshal(rawSpec, &spec); err != nil {
				t.Fatalf("unmarshal exam.Spec: %v", err)
			}
			rawBlocks, err := os.ReadFile(blocksFile)
			if err != nil {
				t.Fatal(err)
			}
			blocks, err := exam.ImportSchedule(spec, rawBlocks, "json")
			if err != nil {
				t.Fatalf("exam.ImportSchedule(%s): %v", src.name, err)
			}
			groups := map[string]bool{}
			for _, g := range spec.TaskGroups {
				groups[g] = true
			}
			if len(spec.Tasks) != 68 || len(groups) != 47 || len(blocks) != 408 || exam.PlannedSlots(spec) != 816 {
				t.Fatalf("%s: tasks=%d groups=%d blocks=%d slots=%d",
					src.name, len(spec.Tasks), len(groups), len(blocks), exam.PlannedSlots(spec))
			}
		})
	}
}

func TestHarborAdapterAndExamplesConformance(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for external benchmark adapters")
	}
	for _, ex := range []struct{ dir, adapter string }{
		{"../../examples/benchmark/file-answer", "adapters/file-answer"},
		{"../../examples/benchmark/repo-repair", "adapters/repo-repair"},
	} {
		t.Run(ex.adapter, func(t *testing.T) {
			root, err := filepath.Abs(ex.dir)
			if err != nil {
				t.Fatal(err)
			}
			p, err := Prepare(context.Background(), filepath.Join(root, ex.adapter), filepath.Join(root, "data"), filepath.Join(tempDir(t), "pack"), PrepareOptions{
				AllowDynamic: true, RequireDisjointGroups: true, Timeout: 30 * time.Second,
			})
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			rep, err := CheckConformance(context.Background(), p, ConformanceOptions{Timeout: 30 * time.Second})
			if err != nil || !rep.InfraOK || rep.Status != ConformanceVerified {
				t.Fatalf("CheckConformance: err=%v status=%s infra_ok=%v uncovered=%v", err, rep.Status, rep.InfraOK, rep.Uncovered)
			}
		})
	}

	t.Run("adapters/harbor", func(t *testing.T) {
		harborDir, err := filepath.Abs("../../adapters/harbor")
		if err != nil {
			t.Fatal(err)
		}
		fakeBin := filepath.Join(tempDir(t), "bin")
		fakeDockerPy := filepath.Join(harborDir, "testdata", "fake_docker.py")
		hasHarbor024 := false
		if _, err := os.Stat(fakeDockerPy); err == nil {
			fakeState := filepath.Join(tempDir(t), "fake-docker-state")
			if err := os.MkdirAll(fakeState, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(fakeBin, "docker"),
				"#!/bin/sh\nexport FAKE_DOCKER_STATE_DIR=\""+fakeState+"\"\nexec python3 \""+fakeDockerPy+"\" \"$@\"\n", 0o755)
			// Only honor an explicitly configured HARBOR_PYTHON; ordinary tests
			// never probe an implicit /tmp venv. Without it, the adapter must
			// fail closed (infra_ok=false) and the subtest still passes.
			if hp := strings.TrimSpace(os.Getenv("HARBOR_PYTHON")); hp != "" {
				if out, vErr := exec.Command(hp, "-c", "import harbor; print(harbor.__version__)").Output(); vErr == nil && strings.TrimSpace(string(out)) == "0.24.0" {
					hasHarbor024 = true
				}
			}
		} else {
			writeFile(t, filepath.Join(fakeBin, "docker"), `#!/usr/bin/env python3
import os, subprocess, sys
args = sys.argv[1:]
if args[:2] == ["image", "inspect"]:
    raise SystemExit(1)
w = args[args.index("--workdir") + 1]
mounts = {}
for i, tok in enumerate(args):
    if tok == "--mount":
        kv = dict(x.split("=", 1) for x in args[i+1].split(",") if "=" in x)
        mounts[kv["dst"]] = kv["src"]
env = dict(os.environ, HARBOR_WORKDIR=mounts[w], HARBOR_VERIFIER_LOGS=mounts["/logs/verifier"])
raise SystemExit(subprocess.call([sys.executable, "-B", os.path.join(mounts["/tests"], "test_outputs.py")], env=env))
`, 0o755)
			hasHarbor024 = true
		}
		t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
		p, err := Prepare(context.Background(), harborDir, filepath.Join(harborDir, "testdata", "hello-container"), filepath.Join(tempDir(t), "harbor-pack"), PrepareOptions{
			AllowDynamic: true, Timeout: 30 * time.Second,
		})
		if err != nil {
			t.Fatalf("Prepare(harbor): %v", err)
		}
		rep, err := CheckConformance(context.Background(), p, ConformanceOptions{Timeout: 30 * time.Second})
		if err != nil {
			t.Fatalf("CheckConformance(harbor): %v", err)
		}
		if hasHarbor024 {
			if !rep.InfraOK || rep.Status != ConformanceVerified {
				t.Fatalf("CheckConformance(harbor): status=%s infra_ok=%v uncovered=%v samples=%+v",
					rep.Status, rep.InfraOK, rep.Uncovered, rep.Samples)
			}
		} else if rep.InfraOK {
			t.Fatalf("expected fail-closed infra_ok=false when harbor==0.24.0 is unavailable, got %+v", rep)
		}
	})
}
