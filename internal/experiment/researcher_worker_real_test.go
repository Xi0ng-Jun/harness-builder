package experiment

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/project"
	"harness-builder/internal/scenario"
)

func TestResearchWorkerRunsDeveloperInstance(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	d := revisionDeveloper(t)
	d.Plan.Project = &project.Project{}
	d.Plan.Project.Developer.Product = "portable"
	d.Plan.Executable = "/bin/false"
	draft := filepath.Join(d.workspace, "researcher")
	expOK(t, os.WriteFile(filepath.Join(draft, "GUIDE.md"), []byte("guide for r1\n"), 0o600))
	trace := filepath.Join(t.TempDir(), "worker-env.txt")
	script := "#!/bin/sh\nenv > " + trace + "\nprintf 'delegated answer\\n' > result.md\n"
	expOK(t, os.WriteFile(filepath.Join(draft, "start"), []byte(script), 0o755))
	meta, err := d.operate("researcher", Object{"action": "save"})
	expOK(t, err)
	if meta["version"] != "r1" {
		t.Fatal(meta)
	}
	d.workerKey = "worker-key"
	d.slots = make(chan struct{}, 1)
	d.workerBaseEnv = []string{
		"PATH=/no-tools",
		"HB_MODEL=dev-model",
		"HB_MODEL_URL=http://127.0.0.1:1",
		"HB_WORKSPACE=" + d.workspace,
		"HB_TASKS=" + filepath.Join(d.State, "practice"),
		"HB_MATERIALS=" + filepath.Join(d.State, "materials"),
		"HB_RESEARCHERS=" + filepath.Join(d.State, "researcher/versions"),
		"HB_BIN=" + filepath.Join(d.dir, "bin"),
	}
	info, err := d.operate("worker", Object{"brief": "investigate revision", "researcher": "r1", "timeout": 30})
	expOK(t, err)
	if info["ok"] != true || info["researcher"] != "r1" || info["result"] != "delegated answer\n" {
		t.Fatalf("unexpected worker receipt: %v", info)
	}
	root, _ := info["directory"].(string)
	rawEnv, err := os.ReadFile(trace)
	expOK(t, err)
	envText := string(rawEnv)
	for _, want := range []string{
		"HB_WORKER=" + filepath.Base(root),
		"HB_RESEARCHER=" + d.researcherPath("r1"),
		"HOME=" + filepath.Join(root, "home"),
		"HB_BRIEF=" + filepath.Join(root, "brief.md"),
		"HB_MODEL_KEY=worker-key",
		"HB_OPS=" + filepath.Join(root, "ops"),
	} {
		if !strings.Contains(envText, want) {
			t.Fatalf("worker env missing %q:\n%s", want, envText)
		}
	}
	briefRaw, err := os.ReadFile(filepath.Join(root, "brief.md"))
	expOK(t, err)
	brief := string(briefRaw)
	for _, want := range []string{delegatedBrief, "investigate revision", "guide for r1"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("worker brief missing %q:\n%s", want, brief)
		}
	}
	for _, name := range []string{"request.json", "receipt.json", "result.md"} {
		if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}

	info, err = d.operate("worker", Object{"brief": "check draft", "researcher": "draft"})
	expOK(t, err)
	if info["ok"] != true || info["researcher"] != "draft" || info["result"] != "delegated answer\n" {
		t.Fatalf("unexpected draft worker receipt: %v", info)
	}
	rawEnv, err = os.ReadFile(trace)
	expOK(t, err)
	if !strings.Contains(string(rawEnv), "HB_RESEARCHER="+draft) {
		t.Fatalf("draft worker env missing draft researcher:\n%s", rawEnv)
	}
}

func TestResearchWorkerUsesScenarioDeveloperCommand(t *testing.T) {
	d := revisionDeveloper(t)
	script := filepath.Join(t.TempDir(), "developer.sh")
	trace := filepath.Join(t.TempDir(), "scenario-worker-env.txt")
	expOK(t, os.WriteFile(script, []byte("#!/bin/sh\nenv > "+trace+"\nprintf 'scenario result\\n' > result.md\n"), 0o755))
	d.Plan.Project = &project.Project{}
	d.Plan.Project.Developer.Product = "scenario"
	d.Plan.Scenario = &scenario.Scenario{Developer: map[string]any{"command": []any{script}}}
	d.Plan.Executable = "/bin/false"
	d.workerKey = "scenario-key"
	d.slots = make(chan struct{}, 1)
	d.workerBaseEnv = []string{
		"PATH=" + filepath.Join(d.dir, "bin") + ":/usr/bin:/bin",
		"HB_MODEL=dev-model",
		"HB_MODEL_URL=http://127.0.0.1:1",
		"HB_WORKSPACE=" + d.workspace,
		"HB_RECORDS=" + filepath.Join(d.State, "dev"),
	}
	info, err := d.operate("worker", Object{"brief": "use scenario developer"})
	expOK(t, err)
	if info["ok"] != true || info["researcher"] != "r0" || info["result"] != "scenario result\n" {
		t.Fatalf("unexpected scenario worker receipt: %v", info)
	}
	rawEnv, err := os.ReadFile(trace)
	expOK(t, err)
	envText := string(rawEnv)
	for _, want := range []string{"HB_MODEL_KEY=scenario-key", "HB_RECORDS=" + filepath.Join(d.State, "dev"),
		"HB_RESEARCHER=" + d.researcherPath("r0")} {
		if !strings.Contains(envText, want) {
			t.Fatalf("scenario worker env missing %q:\n%s", want, envText)
		}
	}
}
