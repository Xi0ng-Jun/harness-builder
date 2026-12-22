package harborimport

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func put(t *testing.T, root, rel, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func makeDockerFreeTask(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	put(t, dir, "task.toml", "schema_version = \"1.4\"\nartifacts = [\"/work/answer\"]\n[environment]\nworkdir = \"/work\"\n", 0644)
	put(t, dir, "instruction.md", "Compute 2+2 and write /work/answer.\n", 0644)
	put(t, dir, "environment/data.txt", "2 2\n", 0644)
	put(t, dir, "tests/test.sh", "#!/bin/sh\nexit 0\n", 0755)
	put(t, dir, "solution/solve.sh", "#!/bin/sh\necho 4 > /work/answer\n", 0755)
	return dir
}

func TestImportDockerFreeTask(t *testing.T) {
	src := makeDockerFreeTask(t, "sum-task")
	destRoot := filepath.Join(t.TempDir(), "tasks")

	if err := Check(src); err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	res, err := Import(src, destRoot, Options{})
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if res.TaskID != "sum-task" || res.Dest != filepath.Join(destRoot, "sum-task") {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !slices.Equal(res.Artifacts, []string{"/work/answer"}) {
		t.Fatalf("unexpected artifacts: %v", res.Artifacts)
	}
	wantFiles := []string{
		"input/data.txt",
		"instruction.md",
		"private/solution/solve.sh",
		"private/task.toml",
		"private/tests/test.sh",
	}
	if !slices.Equal(res.Files, wantFiles) {
		t.Fatalf("got files %v, want %v", res.Files, wantFiles)
	}
	// Verify executable bit preserved on private scripts.
	st, err := os.Stat(filepath.Join(res.Dest, "private/tests/test.sh"))
	if err != nil || st.Mode().Perm()&0100 == 0 {
		t.Fatalf("expected executable test.sh, got %v err=%v", st, err)
	}
	// Re-importing same ID refuses overwrite.
	if _, err := Import(src, destRoot, Options{}); err == nil {
		t.Fatal("expected overwrite refusal")
	}
}

func TestRefuseDockerTasks(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		match string
	}{
		{
			name:  "env-dockerfile",
			setup: func(t *testing.T, dir string) { put(t, dir, "environment/Dockerfile", "FROM debian:stable\n", 0644) },
			match: "environment/Dockerfile",
		},
		{
			name:  "env-compose",
			setup: func(t *testing.T, dir string) { put(t, dir, "environment/docker-compose.yaml", "services: {}\n", 0644) },
			match: "environment/docker-compose.yaml",
		},
		{
			name: "env-docker-image",
			setup: func(t *testing.T, dir string) {
				put(t, dir, "task.toml", "schema_version = \"1.4\"\n[environment]\ndocker_image = \"python:3.12\"\n", 0644)
			},
			match: "docker_image",
		},
		{
			name: "verifier-docker-image",
			setup: func(t *testing.T, dir string) {
				put(t, dir, "task.toml", "schema_version = \"1.4\"\n[verifier.environment]\ndocker_image = \"verifier:1\"\n", 0644)
			},
			match: "verifier.environment",
		},
		{
			name:  "tests-dockerfile",
			setup: func(t *testing.T, dir string) { put(t, dir, "tests/Dockerfile", "FROM alpine\n", 0644) },
			match: "tests/Dockerfile",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := makeDockerFreeTask(t, tc.name)
			tc.setup(t, src)
			destRoot := filepath.Join(t.TempDir(), "tasks")
			err := Check(src)
			if !errors.Is(err, ErrDockerRequired) || !strings.Contains(err.Error(), tc.match) {
				t.Fatalf("Check(%s) = %v, want ErrDockerRequired mentioning %s", tc.name, err, tc.match)
			}
			if _, err := Import(src, destRoot, Options{}); !errors.Is(err, ErrDockerRequired) {
				t.Fatalf("Import(%s) = %v, want ErrDockerRequired", tc.name, err)
			}
			if _, err := os.Stat(destRoot); !os.IsNotExist(err) {
				t.Fatalf("refused import should not create %s", destRoot)
			}
		})
	}
}

func TestRefuseNetworkAndStepsAndInvalidID(t *testing.T) {
	src := makeDockerFreeTask(t, "net-task")
	put(t, src, "task.toml", "[agent]\nallow_internet = true\n", 0644)
	if err := Check(src); err == nil || !strings.Contains(err.Error(), "network") {
		t.Fatalf("expected network error, got %v", err)
	}
	src2 := makeDockerFreeTask(t, "steps-task")
	put(t, src2, "task.toml", "[[steps]]\nname = \"s1\"\n", 0644)
	if err := Check(src2); err == nil || !strings.Contains(err.Error(), "steps") {
		t.Fatalf("expected steps error, got %v", err)
	}
	src3 := makeDockerFreeTask(t, "good-task")
	if _, err := Import(src3, t.TempDir(), Options{TaskID: "../bad"}); err == nil {
		t.Fatal("expected invalid task id error")
	}
}
