package main

import (
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/products"
	"harness-builder/internal/site"
)

func TestProductInstallCLIAndPreparePullImage(t *testing.T) {
	src := t.TempDir()
	desc, err := products.Lookup("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(src, filepath.FromSlash(desc.Program))
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho 2.1.302\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "rt", "claude-code")
	code, handled := productInstallCLI([]string{"product", "install", "claude-code", "--dest", dest, "--from-dir", src}, true)
	if !handled || code != 0 {
		t.Fatalf("productInstallCLI code=%d handled=%v", code, handled)
	}

	// prepare --pull-image must exit 2 (Docker removed).
	if code := prepareCLI(site.Options{}, []string{"--pull-image"}, true); code != 2 {
		t.Fatalf("expected exit 2 for --pull-image, got %d", code)
	}

	// prepare --local --apply --install --product claude-code registers it in site.toml.
	dir := t.TempDir()
	sitePath := filepath.Join(dir, "site.toml")
	rtRoot := filepath.Join(dir, "runtimes")
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if code := prepareCLI(site.Options{}, []string{"--local", "--apply", "--install", "--product", "claude-code", "--runtime-dir", rtRoot, "--from-dir", src}, true); code != 0 {
		t.Fatalf("prepareCLI --install failed with code %d", code)
	}
	s, err := site.Load(sitePath)
	if err != nil {
		t.Fatal(err)
	}
	prod, ok := s.Products["claude-code"]
	if !ok || prod.Check() != nil {
		t.Fatalf("expected valid claude-code product in site.toml, got %+v (ok=%v)", prod, ok)
	}
}
