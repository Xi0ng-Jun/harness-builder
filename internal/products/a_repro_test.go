package products

import (
	"slices"
	"testing"
)

func TestReproA31ClaudeDeveloperEffort(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, tmp+"/rt")
	brief := tmp + "/BRIEF.md"
	write(t, brief, "brief\n", 0o600)
	env := []string{
		"HOME=" + tmp + "/home",
		"HB_BRIEF=" + brief,
		"HB_MODEL_URL=http://127.0.0.1:12345",
		"HB_MODEL_KEY=dev-key",
		"HB_MODEL=dev-model",
		"HB_DEVELOPER_RUNTIME=" + rt,
	}

	for _, args := range [][]string{{"--effort", "max"}, {"--effort=max"}} {
		plan, err := Develop("claude-code", args, env)
		if err != nil {
			t.Fatalf("Develop(%v): unexpected error: %v", args, err)
		}
		em := envMap(t, plan.Env)
		if !slices.Contains(plan.Argv, "--effort") || value(t, plan.Argv[1:], "--effort") != "max" || em["CLAUDE_CODE_EFFORT_LEVEL"] != "max" {
			t.Fatalf("Develop(%v): argv=%v CLAUDE_CODE_EFFORT_LEVEL=%q (want --effort max & env max)",
				args, plan.Argv, em["CLAUDE_CODE_EFFORT_LEVEL"])
		}
	}

	if _, err := Develop("claude-code", []string{"--effort", "typo"}, env); err == nil {
		t.Fatal("Develop([--effort typo]): expected error, got nil")
	}
}

func TestReproA42ConcurrentWaitNotSummed(t *testing.T) {
	d, err := Lookup("dsh")
	if err != nil {
		t.Fatal(err)
	}
	meta := decodeObj(t, `{"isolation_passed":true,"agent_started":true,"timed_out":true,"elapsed_seconds":10,"model":"m","settings":{"reasoning_effort":"max"}}`)
	usage := decodeObj(t, `{"requests":2,"successful_responses":2,"wait_seconds":12,"wait_wall_seconds":5,"request_params":[{"requests":2,"params":{"model":"m","output_config":{"effort":"max"}}}]}`)
	reason, err := Issue(meta, usage, d.Settings, 1.0, false)
	if err != nil || reason != "" {
		t.Fatalf("concurrent wait with wall=5/10 and cumulative=12 failed: reason=%q err=%v", reason, err)
	}
}
