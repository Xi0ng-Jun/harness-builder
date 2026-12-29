package benchmark

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnvironmentAndExecutionProfileResolution(t *testing.T) {
	imgA := "sha256:" + strings.Repeat("a", 64)
	imgB := "sha256:" + strings.Repeat("b", 64)
	imgC := "sha256:" + strings.Repeat("c", 64)

	t.Run("image_id_strict_validation_and_IMAGE_UNLOCKED", func(t *testing.T) {
		for _, bad := range []string{"", "ubuntu:22.04", "sha256:short", "sha256:" + strings.Repeat("A", 64), "repo@sha256:" + strings.Repeat("a", 64)} {
			if IsLockedImageID(bad) {
				t.Errorf("IsLockedImageID(%q) = true, want false", bad)
			}
			if err := ValidateLockedImageID(bad, "ubuntu:22.04", "solver"); !IsEnvironmentError(err, ErrCodeImageUnlocked) {
				t.Errorf("ValidateLockedImageID(%q) = %v, want IMAGE_UNLOCKED", bad, err)
			}
		}
		if !IsLockedImageID(imgA) {
			t.Fatal("valid locked image_id rejected")
		}
		taskEnv := EnvironmentProfile{ID: "env-py", Backend: BackendDocker, ImageRef: "python:3.12-slim", WorkDir: "/workspace", User: "agent"}
		prodEnv := EnvironmentProfile{ID: "portable", Backend: BackendDocker, WorkDir: "/workspace", User: "agent"}
		if _, err := ResolveExecutionProfile(taskEnv, prodEnv, "solver"); !IsEnvironmentError(err, ErrCodeImageUnlocked) {
			t.Fatalf("expected IMAGE_UNLOCKED for mutable tag without image_id, got %v", err)
		}
	})

	t.Run("workdir_and_user_validation", func(t *testing.T) {
		for _, badWD := range []string{"", "/", "relative/work", "/work/../etc", "/work/."} {
			if err := ValidateContainerWorkDir(badWD); err == nil {
				t.Errorf("expected workdir %q rejected", badWD)
			}
		}
		for _, okWD := range []string{"/work", "/app", "/hb/adapter", "/workspace/project"} {
			if err := ValidateContainerWorkDir(okWD); err != nil {
				t.Errorf("expected workdir %q accepted, got %v", okWD, err)
			}
		}
		for _, badU := range []string{"", "0", "00", "0:1000", "1000:0", "root", "ROOT", "root:1000", "root:agent", "agent:root", "agent:0"} {
			if err := ValidateContainerUser(badU); err == nil {
				t.Errorf("expected user %q rejected", badU)
			}
		}
		for _, okU := range []string{"agent", "agent:agent", "1000", "1000:1000", "agent:1000", "1000:users"} {
			if err := ValidateContainerUser(okU); err != nil {
				t.Errorf("expected user %q accepted, got %v", okU, err)
			}
		}
	})

	t.Run("conflicts_fail_ENVIRONMENT_INCOMPATIBLE_unless_matrix_reconciles", func(t *testing.T) {
		taskEnv := EnvironmentProfile{
			ID: "env-py", Backend: BackendDocker, ImageID: imgA, Platform: "linux/amd64",
			WorkDir: "/app", User: "agent", Entrypoint: []string{"/bin/task"}, Env: map[string]string{"K": "1"},
		}
		prodConflictImg := EnvironmentProfile{ID: "p1", Backend: BackendDocker, ImageID: imgB, WorkDir: "/app", User: "agent"}
		if _, err := ResolveExecutionProfile(taskEnv, prodConflictImg, "solver"); !IsEnvironmentError(err, ErrCodeEnvironmentIncompatible) {
			t.Fatalf("expected ENVIRONMENT_INCOMPATIBLE for conflicting image, got %v", err)
		}

		// Explicit matrix override reconciles toolchain + product image, user, workdir, entrypoint, and env.
		matrix := EnvironmentProfile{
			ImageID: imgC, WorkDir: "/combined", User: "1000:1000",
			Entrypoint: []string{"/bin/combined"}, Env: map[string]string{"K": "merged"},
		}
		prodConflictMulti := EnvironmentProfile{
			ID: "p1", Backend: BackendDocker, ImageID: imgB, WorkDir: "/prod", User: "2000:2000",
			Entrypoint: []string{"/bin/prod"}, Env: map[string]string{"K": "2"},
		}
		if _, err := ResolveExecutionProfile(taskEnv, prodConflictMulti, "solver"); !IsEnvironmentError(err, ErrCodeEnvironmentIncompatible) {
			t.Fatalf("expected ENVIRONMENT_INCOMPATIBLE without matrix, got %v", err)
		}
		resolved, err := ResolveExecutionProfile(taskEnv, prodConflictMulti, "solver", matrix)
		if err != nil {
			t.Fatalf("expected matrix override to reconcile conflicts, got %v", err)
		}
		if resolved.ImageID != imgC || resolved.WorkDir != "/combined" || resolved.User != "1000:1000" || resolved.Env["K"] != "merged" || resolved.Platform != "linux/amd64" {
			t.Fatalf("unexpected resolved profile: %+v", resolved)
		}

		// Platform conflicts cannot be silently overridden.
		prodArm := EnvironmentProfile{ID: "p1", Backend: BackendDocker, ImageID: imgA, Platform: "linux/arm64", WorkDir: "/app", User: "agent"}
		if _, err := ResolveExecutionProfile(taskEnv, prodArm, "solver", matrix); !IsEnvironmentError(err, ErrCodeEnvironmentIncompatible) {
			t.Fatalf("expected ENVIRONMENT_INCOMPATIBLE on platform mismatch even with matrix, got %v", err)
		}
	})
}

func TestScratchPermissions0700(t *testing.T) {
	f := newFixture(t)
	probePath := filepath.Join(tempDir(t), "modes.txt")
	probe := "#!/usr/bin/env python3\nimport json, os, stat, sys\nreq = json.loads(sys.stdin.read())\n" +
		"with open(" + mustJSON(probePath) + ", 'a') as out:\n" +
		"    for k in ('base', 'submission', 'output'):\n" +
		"        m = stat.S_IMODE(os.lstat(req[k]).st_mode)\n" +
		"        out.write(f'{k}:{m & 0o077}\\n')\n" +
		"    sm = stat.S_IMODE(os.lstat(os.path.dirname(req['base'])).st_mode)\n" +
		"    out.write(f'scratch:{sm & 0o077}\\n')\n" +
		"ans = os.path.join(req['submission'], 'answer.txt')\n" +
		"exp = os.path.join(req['private'], 'expected.txt')\n" +
		"sc = 1 if (os.path.isfile(ans) and open(ans).read() == open(exp).read()) else 0\n" +
		"open(os.path.join(req['output'], 'result.txt'), 'w').write('ok\\n')\n" +
		"print(json.dumps({'schema':1,'status':'scored','score':sc,'evidence':['result.txt'],'execution':{'cwd':req['submission'],'services':[{'name':'t','argv':['ok'],'exit_code':0}]}}))\n"
	g := withScripts(t, f, probe, probe)
	p := preparePack(t, g)
	rep, err := CheckConformance(context.Background(), p, ConformanceOptions{ProofDir: filepath.Join(tempDir(t), "proofs")})
	if err != nil || rep.Status != ConformanceVerified {
		t.Fatalf("CheckConformance: err=%v rep=%+v", err, rep)
	}
	raw, err := os.ReadFile(probePath)
	if err != nil || len(raw) == 0 {
		t.Fatalf("missing permission probe output: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if !strings.HasSuffix(line, ":0") {
			t.Fatalf("mid-grading scratch dir had non-zero group/other bits (mode & 0o077 != 0): %s", line)
		}
	}
}
