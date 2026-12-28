package benchmark

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"harness-builder/internal/identity"
)

// baseAndWork creates a clean baseline and an agent workspace copied from it.
func baseAndWork(t *testing.T) (base, work, hash string) {
	t.Helper()
	root := tempDir(t)
	base, work = filepath.Join(root, "base"), filepath.Join(root, "work")
	writeFile(t, filepath.Join(base, "src", "main.c"), "int main(){return 1;}\n", 0o644)
	writeFile(t, filepath.Join(base, "src", "util.c"), "void u(){}\n", 0o644)
	writeFile(t, filepath.Join(base, "run.sh"), "#!/bin/sh\n", 0o644)
	writeFile(t, filepath.Join(base, "docs", "old.txt"), "old\n", 0o644)
	if err := os.CopyFS(work, os.DirFS(base)); err != nil {
		t.Fatal(err)
	}
	var err error
	if hash, err = identity.Tree(base); err != nil {
		t.Fatal(err)
	}
	return base, work, hash
}

func patchSpec() SubmissionSpec {
	return SubmissionSpec{Kind: "patch", MaxBytes: 1 << 20, MaxFiles: 100}
}

func roundTrip(t *testing.T, base, work, hash string, spec SubmissionSpec) *SubmissionManifest {
	t.Helper()
	dest := filepath.Join(tempDir(t), "submission")
	m, err := Capture(base, work, dest, spec, hash)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if m.Violation != nil {
		return m
	}
	target := filepath.Join(tempDir(t), "applied")
	am, err := Apply(base, dest, target)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if am.Digest != m.Digest {
		t.Fatal("apply returned a different manifest")
	}
	got, _ := identity.Tree(target)
	if got != m.ResultHash {
		t.Fatal("applied tree differs from captured result")
	}
	if spec.Kind == "patch" {
		want, _ := identity.Tree(work)
		if got != want {
			t.Fatal("patch replay differs from workspace")
		}
	}
	return m
}

func TestSubmissionRoundTrip(t *testing.T) {
	t.Run("patch add modify delete exec untracked", func(t *testing.T) {
		base, work, hash := baseAndWork(t)
		writeFile(t, filepath.Join(work, "src", "main.c"), "int main(){return 0;}\n", 0o644)
		os.Remove(filepath.Join(work, "src", "util.c"))
		os.Chmod(filepath.Join(work, "run.sh"), 0o755)
		writeFile(t, filepath.Join(work, "new", "deep", "untracked.txt"), "new\n", 0o644)
		os.RemoveAll(filepath.Join(work, "docs"))
		os.MkdirAll(filepath.Join(work, "emptydir"), 0o755)
		m := roundTrip(t, base, work, hash, patchSpec())
		if m.Empty || m.Violation != nil || m.FileCount != 3 {
			t.Fatalf("unexpected manifest %+v", m)
		}
		ops := map[string]string{}
		for _, c := range m.Changes {
			ops[c.Path] = c.Op
		}
		want := map[string]string{"src/main.c": "modify", "src/util.c": "delete", "run.sh": "modify",
			"new/deep/untracked.txt": "add", "docs/old.txt": "delete"}
		for p, op := range want {
			if ops[p] != op {
				t.Errorf("%s: op %q want %q (%v)", p, ops[p], op, ops)
			}
		}
	})
	t.Run("tree and file kinds", func(t *testing.T) {
		base, work, hash := baseAndWork(t)
		writeFile(t, filepath.Join(work, "src", "extra.c"), "x\n", 0o755)
		writeFile(t, filepath.Join(work, "outside.txt"), "ignored\n", 0o644)
		m := roundTrip(t, base, work, hash, SubmissionSpec{Kind: "tree", Paths: []string{"src"}, MaxBytes: 1 << 20, MaxFiles: 10})
		if m.FileCount != 3 || m.Empty {
			t.Fatalf("tree manifest %+v", m)
		}
		writeFile(t, filepath.Join(work, "answer.txt"), "42\n", 0o644)
		m = roundTrip(t, base, work, hash, SubmissionSpec{Kind: "file", Paths: []string{"answer.txt"}, MaxBytes: 100, MaxFiles: 1})
		if m.FileCount != 1 || m.Empty {
			t.Fatalf("file manifest %+v", m)
		}
	})
	t.Run("empty is valid", func(t *testing.T) {
		base, work, hash := baseAndWork(t)
		m := roundTrip(t, base, work, hash, patchSpec())
		if !m.Empty || m.Violation != nil || len(m.Changes) != 0 {
			t.Fatalf("empty manifest %+v", m)
		}
		m = roundTrip(t, base, work, hash, SubmissionSpec{Kind: "file", Paths: []string{"answer.txt"}, MaxBytes: 100, MaxFiles: 1})
		if !m.Empty {
			t.Fatal("missing answer must be an empty submission")
		}
	})
	t.Run("over limit records violation", func(t *testing.T) {
		base, work, hash := baseAndWork(t)
		writeFile(t, filepath.Join(work, "big.bin"), string(make([]byte, 2048)), 0o644)
		dest := filepath.Join(tempDir(t), "s")
		m, err := Capture(base, work, dest, SubmissionSpec{Kind: "patch", MaxBytes: 1024, MaxFiles: 100}, hash)
		if err != nil || m.Violation == nil || m.Violation.Code != "MAX_BYTES" {
			t.Fatalf("want MAX_BYTES violation, got %v %+v", err, m)
		}
		if entries, _ := os.ReadDir(filepath.Join(dest, "content")); len(entries) != 0 {
			t.Fatal("violating submission stored partial content")
		}
		if _, err := Apply(base, dest, filepath.Join(tempDir(t), "a")); err == nil {
			t.Fatal("violating submission applied")
		}
		for i := range 3 {
			writeFile(t, filepath.Join(work, "f", string(rune('a'+i))), "x", 0o644)
		}
		os.Remove(filepath.Join(work, "big.bin"))
		m, err = Capture(base, work, filepath.Join(tempDir(t), "s"), SubmissionSpec{Kind: "patch", MaxBytes: 1024, MaxFiles: 2}, hash)
		if err != nil || m.Violation == nil || m.Violation.Code != "MAX_FILES" {
			t.Fatalf("want MAX_FILES violation, got %v %+v", err, m)
		}
	})
	t.Run("illegal entries refused", func(t *testing.T) {
		cases := map[string]func(work string){
			"fifo": func(w string) { syscall.Mkfifo(filepath.Join(w, "pipe"), 0o644) },
			"hardlink": func(w string) {
				os.Link(filepath.Join(w, "src", "main.c"), filepath.Join(w, "src", "alias.c"))
			},
			"escaping symlink": func(w string) { os.Symlink("/etc/passwd", filepath.Join(w, "src", "link")) },
			"symlinked dir":    func(w string) { os.RemoveAll(filepath.Join(w, "docs")); os.Symlink("/tmp", filepath.Join(w, "docs")) },
		}
		for name, mutate := range cases {
			base, work, hash := baseAndWork(t)
			mutate(work)
			_, err := Capture(base, work, filepath.Join(tempDir(t), "s"), patchSpec(), hash)
			var se *SubmissionError
			if !errors.As(err, &se) {
				t.Errorf("%s: want SubmissionError, got %v", name, err)
			}
		}
		base, work, hash := baseAndWork(t)
		if _, err := Capture(base, work, filepath.Join(tempDir(t), "s"), SubmissionSpec{Kind: "tree", Paths: []string{"../x"}, MaxBytes: 1, MaxFiles: 1}, hash); err == nil {
			t.Error("escaping path accepted")
		}
		if _, err := Capture(base, work, filepath.Join(tempDir(t), "s"), patchSpec(), "0000"); err == nil {
			t.Error("wrong base hash accepted")
		}
		// A local relative symlink is allowed only under symlink_policy = "local".
		os.Symlink("main.c", filepath.Join(work, "src", "current.c"))
		if _, err := Capture(base, work, filepath.Join(tempDir(t), "s"), patchSpec(), hash); err == nil {
			t.Error("symlink accepted under refuse policy")
		}
		spec := patchSpec()
		spec.SymlinkPolicy = "local"
		roundTrip(t, base, work, hash, spec)
		// A chain whose text looks local but really escapes is refused.
		base, work, hash = baseAndWork(t)
		os.MkdirAll(filepath.Join(work, "x"), 0o755)
		os.Symlink("..", filepath.Join(work, "x", "y"))
		os.Symlink("y/..", filepath.Join(work, "x", "z"))
		var se *SubmissionError
		if _, err := Capture(base, work, filepath.Join(tempDir(t), "s"), spec, hash); !errors.As(err, &se) || se.Path != "x/z" {
			t.Errorf("escaping symlink chain accepted: %v", err)
		}
	})
	t.Run("tampered submission rejected", func(t *testing.T) {
		base, work, hash := baseAndWork(t)
		writeFile(t, filepath.Join(work, "src", "main.c"), "changed\n", 0o644)
		dest := filepath.Join(tempDir(t), "s")
		if _, err := Capture(base, work, dest, patchSpec(), hash); err != nil {
			t.Fatal(err)
		}
		makeWritable(dest)
		flipByte(t, filepath.Join(dest, "content", "src", "main.c"), "changed", "chanGed")
		if _, err := Apply(base, dest, filepath.Join(tempDir(t), "a")); err == nil {
			t.Fatal("tampered content applied")
		}
	})
}
