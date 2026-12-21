package experiment

import (
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/identity"
)

func restoreTestWrite(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func restoreTestMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s: mode %o, want %o", path, got, want)
	}
}

func TestRestoreCandidateCopiesWritableTreeAndPreservesExecutableBits(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "v0")
	restoreTestWrite(t, filepath.Join(source, "MANIFEST.md"), "claims\n", 0444)
	restoreTestWrite(t, filepath.Join(source, "bin", "tool"), "#!/bin/sh\n", 0555)
	restoreTestWrite(t, filepath.Join(source, "config", "settings.json"), "{}\n", 0444)
	if err := os.Mkdir(filepath.Join(source, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(source, "bin"), filepath.Join(source, "config"), filepath.Join(source, "empty"), source} {
		if err := os.Chmod(dir, 0555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(path, 0700)
			}
			return nil
		})
	})
	hash, err := identity.Tree(source)
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(root, "workspace")
	if err = os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err = restoreCandidate(source, workspace, "./candidates/./units", hash); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(workspace, "candidates", "units")
	if got, err := identity.Tree(dest); err != nil || got != hash {
		t.Fatalf("restored tree %q, want %q: %v", got, hash, err)
	}
	restoreTestMode(t, dest, 0700)
	restoreTestMode(t, filepath.Join(dest, "bin"), 0700)
	restoreTestMode(t, filepath.Join(dest, "config"), 0700)
	restoreTestMode(t, filepath.Join(dest, "empty"), 0700)
	restoreTestMode(t, filepath.Join(dest, "MANIFEST.md"), 0600)
	restoreTestMode(t, filepath.Join(dest, "bin", "tool"), 0700)
	restoreTestMode(t, filepath.Join(dest, "config", "settings.json"), 0600)
	if body, err := os.ReadFile(filepath.Join(dest, "bin", "tool")); err != nil || string(body) != "#!/bin/sh\n" {
		t.Fatalf("restored body %q: %v", body, err)
	}
	if err = os.WriteFile(filepath.Join(dest, "new.txt"), []byte("writable"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dest, "MANIFEST.md"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := identity.Tree(source); err != nil || got != hash {
		t.Fatalf("source changed: %q: %v", got, err)
	}
	restoreTestMode(t, filepath.Join(source, "MANIFEST.md"), 0444)
	restoreTestMode(t, filepath.Join(source, "bin", "tool"), 0555)
}

func TestRestoreCandidateRejectsUnsafeTargetsAndExistingPaths(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "v0")
	restoreTestWrite(t, filepath.Join(source, "MANIFEST.md"), "claims\n", 0600)
	hash, err := identity.Tree(source)
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(root, "workspace")
	outside := filepath.Join(root, "outside")
	if err = os.MkdirAll(filepath.Join(workspace, "existing"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(workspace, "harness"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	restoreTestWrite(t, filepath.Join(workspace, "existing", "keep.txt"), "keep\n", 0600)
	restoreTestWrite(t, filepath.Join(workspace, "file.txt"), "file\n", 0600)
	if err = os.Symlink(outside, filepath.Join(workspace, "link")); err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{
		"", ".", "..", "../copy", "link/copy", "harness", "harness/nested",
		"candidates/../copy", "existing", "file.txt", filepath.Join(outside, "copy"),
	} {
		if err = restoreCandidate(source, workspace, relative, hash); err == nil {
			t.Fatalf("accepted target %q", relative)
		}
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "existing", "keep.txt")); err != nil || string(body) != "keep\n" {
		t.Fatalf("existing target changed: %q: %v", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "file.txt")); err != nil || string(body) != "file\n" {
		t.Fatalf("existing file changed: %q: %v", body, err)
	}
	if _, err = os.Lstat(filepath.Join(outside, "copy")); !os.IsNotExist(err) {
		t.Fatalf("escaped target exists: %v", err)
	}
	if err = os.Symlink(source, filepath.Join(root, "linked-source")); err != nil {
		t.Fatal(err)
	}
	if err = restoreCandidate(filepath.Join(root, "linked-source"), workspace, "copy", hash); err == nil {
		t.Fatal("accepted linked source")
	}
	linkedWorkspace := filepath.Join(root, "linked-workspace")
	if err = os.Symlink(workspace, linkedWorkspace); err != nil {
		t.Fatal(err)
	}
	if err = restoreCandidate(source, linkedWorkspace, "copy", hash); err == nil {
		t.Fatal("accepted linked workspace")
	}
	if _, err = os.Lstat(filepath.Join(workspace, "copy")); !os.IsNotExist(err) {
		t.Fatalf("rejected restore created target: %v", err)
	}
}

func TestRestoreCandidateVerifiesHashAndRejectsSourceLinks(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "v0")
	restoreTestWrite(t, filepath.Join(source, "file.txt"), "content\n", 0644)
	hash, err := identity.Tree(source)
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(root, "workspace")
	if err = os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err = restoreCandidate(source, workspace, "wrong-hash", hash+"0"); err == nil {
		t.Fatal("accepted mismatched hash")
	}
	if _, err = os.Lstat(filepath.Join(workspace, "wrong-hash")); !os.IsNotExist(err) {
		t.Fatalf("hash mismatch created target: %v", err)
	}
	if err = os.Symlink("file.txt", filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	linkedHash, err := identity.Tree(source)
	if err != nil {
		t.Fatal(err)
	}
	if err = restoreCandidate(source, workspace, "linked-tree", linkedHash); err == nil {
		t.Fatal("accepted source containing a link")
	}
	if _, err = os.Lstat(filepath.Join(workspace, "linked-tree")); !os.IsNotExist(err) {
		t.Fatalf("linked source created target: %v", err)
	}
}
