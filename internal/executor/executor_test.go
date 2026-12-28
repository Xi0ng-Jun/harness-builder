package executor

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSpecPersistsRedacted(t *testing.T) {
	s := Spec{ID: "r", Backend: "docker", Argv: []string{"/bin/agent"}, Env: []string{"HB_MODEL_KEY=hb-secret", "HB_MODEL_URL=http://x"},
		Owner: "o", StateDir: "/state", User: "1000:1000"}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, leak := range []string{"hb-secret", "http://x", "/state", "1000:1000"} {
		if strings.Contains(text, leak) {
			t.Fatalf("persisted spec leaks %q: %s", leak, text)
		}
	}
	var back struct{ Env []string }
	json.Unmarshal(raw, &back)
	if len(back.Env) != 2 || back.Env[0] != "HB_MODEL_KEY=<redacted>" || !strings.Contains(text, `"/bin/agent"`) {
		t.Fatalf("redacted spec lost structure: %s", text)
	}
	if s.Env[0] != "HB_MODEL_KEY=hb-secret" {
		t.Fatal("Redacted mutated the original spec")
	}
}

func TestForBackendNoSilentDowngrade(t *testing.T) {
	if _, err := ForBackend("dockr"); err == nil {
		t.Fatal("unknown backend accepted")
	}
	if b, _ := ForBackend("docker"); b == nil {
		t.Fatal("docker backend missing")
	} else if _, ok := b.(Docker); !ok {
		t.Fatalf("docker resolved to %T", b)
	}
}
