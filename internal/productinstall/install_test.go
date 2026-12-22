package productinstall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/products"
)

func makeFakeRuntime(t *testing.T, dir, relProgram, versionLine string) {
	t.Helper()
	exe := filepath.Join(dir, filepath.FromSlash(relProgram))
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho " + versionLine + "\n"
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestInstallOfflineFromDirAndReuse(t *testing.T) {
	src := t.TempDir()
	dest := filepath.Join(t.TempDir(), "claude-code")
	desc, err := products.Lookup("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	makeFakeRuntime(t, src, desc.Program, "2.1.302")

	rec, err := Install(Options{
		Product: "claude-code",
		Dest:    dest,
		FromDir: src,
	})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if rec.Product != "claude-code" || rec.Version != ClaudeCodeVersion || rec.Reused {
		t.Fatalf("unexpected receipt: %+v", rec)
	}
	if prob := products.RuntimeProblem(dest, desc); prob != "" {
		t.Fatalf("RuntimeProblem: %s", prob)
	}
	if _, err := os.Stat(filepath.Join(dest, ReceiptFile)); err != nil {
		t.Fatalf("missing receipt file: %v", err)
	}

	// Second install must reuse verified receipt.
	rec2, err := Install(Options{
		Product: "claude-code",
		Dest:    dest,
		FromDir: src,
	})
	if err != nil {
		t.Fatalf("reuse failed: %v", err)
	}
	if !rec2.Reused || rec2.LauncherSHA256 != rec.LauncherSHA256 {
		t.Fatalf("expected reused receipt, got %+v", rec2)
	}

	// Tampered launcher must be refused on reuse.
	if err := os.WriteFile(filepath.Join(dest, filepath.FromSlash(desc.Program)), []byte("#!/bin/sh\necho tampered\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(Options{Product: "claude-code", Dest: dest, FromDir: src}); err == nil {
		t.Fatal("expected refusal for tampered launcher")
	}
}

func TestInstallSourceEnvAndUnknownProduct(t *testing.T) {
	src := t.TempDir()
	dest := filepath.Join(t.TempDir(), "codex")
	desc, err := products.Lookup("codex")
	if err != nil {
		t.Fatal(err)
	}
	makeFakeRuntime(t, filepath.Join(src, "codex"), desc.Program, "0.169.0")

	rec, err := Install(Options{
		Product: "codex",
		Dest:    dest,
		Env:     []string{SourceEnv + "=" + src, "PATH=/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("Install via %s failed: %v", SourceEnv, err)
	}
	if rec.Product != "codex" || rec.DetectedVersion != "0.169.0" {
		t.Fatalf("unexpected codex receipt: %+v", rec)
	}

	if _, err := Install(Options{Product: "bogus", Dest: filepath.Join(t.TempDir(), "b")}); err == nil || !strings.Contains(err.Error(), "unknown built-in product") {
		t.Fatalf("expected unknown product error, got %v", err)
	}
}

func TestScrubRemovesSecrets(t *testing.T) {
	env := []string{
		"ANTHROPIC_API_KEY=sk-ant-super-secret-value-123456",
		"OPENAI_API_KEY=sk-proj-secret-abcdefg",
		"PATH=/usr/bin:/bin",
	}
	got := Scrub("failed with sk-ant-super-secret-value-123456 and sk-proj-secret-abcdefg", env)
	if strings.Contains(got, "sk-ant-super-secret-value-123456") || strings.Contains(got, "sk-proj-secret-abcdefg") {
		t.Fatalf("Scrub leaked secret: %s", got)
	}
}
