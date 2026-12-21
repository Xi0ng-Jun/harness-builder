package experiment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func vdWrite(t *testing.T, root, name string, data []byte, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func vdSameJSON(t *testing.T, got, want any) {
	t.Helper()
	g, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(g) != string(w) {
		t.Fatalf("got %s, want %s", g, w)
	}
}

func TestVersionDiffGoBasicChanges(t *testing.T) {
	old, new := t.TempDir(), t.TempDir()
	vdWrite(t, old, "same.txt", []byte("same\n"), 0644)
	vdWrite(t, new, "same.txt", []byte("same\n"), 0644)
	vdWrite(t, old, "change.txt", []byte("a\nb\nc\n"), 0644)
	vdWrite(t, new, "change.txt", []byte("a\nB\nc\n"), 0644)
	vdWrite(t, old, "exec.sh", []byte("run\n"), 0644)
	vdWrite(t, new, "exec.sh", []byte("run\n"), 0755)
	vdWrite(t, old, "delete.txt", []byte("old\n"), 0644)
	vdWrite(t, new, "add.txt", []byte("new\n"), 0644)
	vdWrite(t, old, "dir/nested.txt", []byte("n1\n"), 0644)
	vdWrite(t, new, "dir/nested.txt", []byte("n2\n"), 0644)
	vdWrite(t, old, "newline.txt", []byte("a\n"), 0644)
	vdWrite(t, new, "newline.txt", []byte("a"), 0644)
	vdWrite(t, old, "binary.dat", []byte{0, 'x'}, 0644)
	vdWrite(t, new, "binary.dat", []byte{0, 'y'}, 0644)
	vdWrite(t, old, "invalid.txt", []byte{0xff}, 0644)
	vdWrite(t, new, "invalid.txt", []byte{0xfe}, 0644)
	vdWrite(t, old, "nul.txt", []byte("a\x00b"), 0644)
	vdWrite(t, new, "nul.txt", []byte("a\x00c"), 0644)
	vdWrite(t, old, "big.txt", []byte(strings.Repeat("x", versionTextBytes+1)), 0644)
	vdWrite(t, new, "big.txt", []byte(strings.Repeat("y", versionTextBytes+1)), 0644)

	got, err := versionDiff(old, new)
	if err != nil {
		t.Fatal(err)
	}
	vdSameJSON(t, got, Object{
		"changes": []any{
			Object{"file": "add.txt", "before": nil, "after": 4, "patch": "--- add.txt\n+++ add.txt\n@@ -0,0 +1 @@\n+new"},
			Object{"file": "big.txt", "before": 65537, "after": 65537, "binary_or_large": true},
			Object{"file": "binary.dat", "before": 2, "after": 2, "binary_or_large": true},
			Object{"file": "change.txt", "before": 6, "after": 6, "patch": "--- change.txt\n+++ change.txt\n@@ -1,3 +1,3 @@\n a\n-b\n+B\n c"},
			Object{"file": "delete.txt", "before": 4, "after": nil, "patch": "--- delete.txt\n+++ delete.txt\n@@ -1 +0,0 @@\n-old"},
			Object{"file": "dir/nested.txt", "before": 3, "after": 3, "patch": "--- dir/nested.txt\n+++ dir/nested.txt\n@@ -1 +1 @@\n-n1\n+n2"},
			Object{"file": "exec.sh", "before": 4, "after": 4, "patch": ""},
			Object{"file": "invalid.txt", "before": 1, "after": 1, "binary_or_large": true},
			Object{"file": "newline.txt", "before": 2, "after": 1, "patch": ""},
			Object{"file": "nul.txt", "before": 3, "after": 3, "binary_or_large": true},
		},
		"truncated": false,
	})
}

func TestVersionDiffGoDifflibPatches(t *testing.T) {
	cases := []struct {
		name, left, right, patch string
	}{
		{
			name:  "multi hunk",
			left:  "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nm\nn\no\np\nq\nr\ns\nt\n",
			right: "a\nb\nc\nX\ne\nf\ng\nh\ni\nj\nk\nl\nm\nn\no\np\nq\nr\ns\nY\n",
			patch: "--- f.txt\n+++ f.txt\n@@ -1,7 +1,7 @@\n a\n b\n c\n-d\n+X\n e\n f\n g\n@@ -17,4 +17,4 @@\n q\n r\n s\n-t\n+Y",
		},
		{
			name:  "repeated lines",
			left:  "x\na\nx\nb\nx\nc\nx\n",
			right: "x\nb\nx\na\nx\nc\nx\n",
			patch: "--- f.txt\n+++ f.txt\n@@ -1,7 +1,7 @@\n+x\n+b\n x\n a\n x\n-b\n-x\n c\n x",
		},
		{
			name:  "empty lines",
			left:  "\n\na\n\n",
			right: "\n\na\nb\n\n",
			patch: "--- f.txt\n+++ f.txt\n@@ -1,4 +1,5 @@\n \n \n a\n+b\n ",
		},
		{
			name:  "quotes",
			left:  "one'two\n",
			right: "one\"two\n",
			patch: "--- f.txt\n+++ f.txt\n@@ -1 +1 @@\n-one'two\n+one\"two",
		},
		{
			name:  "crlf splits like python",
			left:  "a\r\nb\r\n",
			right: "a\nb\n",
			patch: "",
		},
		{
			name:  "insert context",
			left:  "a\nb\n",
			right: "a\nb\nc\nd\ne\n",
			patch: "--- f.txt\n+++ f.txt\n@@ -1,2 +1,5 @@\n a\n b\n+c\n+d\n+e",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old, new := t.TempDir(), t.TempDir()
			vdWrite(t, old, "f.txt", []byte(tc.left), 0644)
			vdWrite(t, new, "f.txt", []byte(tc.right), 0644)
			got, err := versionDiff(old, new)
			if err != nil {
				t.Fatal(err)
			}
			changes := got["changes"].([]any)
			if len(changes) != 1 {
				t.Fatal(got)
			}
			if patch, ok := changes[0].(Object)["patch"]; !ok || patch != tc.patch {
				t.Fatalf("patch %q, want %q", patch, tc.patch)
			}
		})
	}
}

func TestVersionDiffGoTextAndSizeLimits(t *testing.T) {
	t.Run("exact text limit is readable", func(t *testing.T) {
		old, new := t.TempDir(), t.TempDir()
		lines := make([]string, 8)
		for i := range lines {
			lines[i] = strings.Repeat(string(rune('a'+i)), 8191) + "\n"
		}
		left := strings.Join(lines, "")
		right := strings.Repeat("a", 8190) + "b\n" + strings.Join(lines[1:], "")
		vdWrite(t, old, "f.txt", []byte(left), 0644)
		vdWrite(t, new, "f.txt", []byte(right), 0644)
		got, err := versionDiff(old, new)
		if err != nil {
			t.Fatal(err)
		}
		changes := got["changes"].([]any)
		if len(changes) != 1 {
			t.Fatal(got)
		}
		row := changes[0].(Object)
		if _, ok := row["patch"].(string); !ok {
			t.Fatalf("expected a patch, got %v", row)
		}
		if _, ok := row["binary_or_large"]; ok {
			t.Fatal(row)
		}
	})

	t.Run("unchanged large file is compared in chunks and omitted", func(t *testing.T) {
		old, new := t.TempDir(), t.TempDir()
		data := []byte(strings.Repeat("x", versionTextBytes+1))
		vdWrite(t, old, "f.bin", data, 0644)
		vdWrite(t, new, "f.bin", data, 0644)
		got, err := versionDiff(old, new)
		if err != nil {
			t.Fatal(err)
		}
		vdSameJSON(t, got, Object{"changes": []any{}, "truncated": false})
	})

	t.Run("executable change on large file reports binary_or_large", func(t *testing.T) {
		old, new := t.TempDir(), t.TempDir()
		data := []byte(strings.Repeat("x", versionTextBytes+1))
		vdWrite(t, old, "f.txt", data, 0644)
		vdWrite(t, new, "f.txt", data, 0755)
		got, err := versionDiff(old, new)
		if err != nil {
			t.Fatal(err)
		}
		changes := got["changes"].([]any)
		if len(changes) != 1 || changes[0].(Object)["binary_or_large"] != true {
			t.Fatal(got)
		}
	})
}

func TestVersionDiffGoTruncation(t *testing.T) {
	t.Run("default limit truncates an oversized row", func(t *testing.T) {
		old, new := t.TempDir(), t.TempDir()
		vdWrite(t, old, "f.txt", []byte(strings.Repeat("old line\n", 4000)), 0644)
		vdWrite(t, new, "f.txt", []byte(strings.Repeat("new line\n", 4000)), 0644)
		got, err := versionDiff(old, new)
		if err != nil {
			t.Fatal(err)
		}
		vdSameJSON(t, got, Object{"changes": []any{}, "truncated": true})
	})

	t.Run("limit is inclusive and keeps earlier rows", func(t *testing.T) {
		old, new := t.TempDir(), t.TempDir()
		vdWrite(t, old, "a.txt", []byte("a\n"), 0644)
		vdWrite(t, old, "b.txt", []byte("b\n"), 0644)
		vdWrite(t, new, "a.txt", []byte("A\n"), 0644)
		vdWrite(t, new, "b.txt", []byte("B\n"), 0644)
		aRow := Object{"file": "a.txt", "before": 2, "after": 2, "patch": "--- a.txt\n+++ a.txt\n@@ -1 +1 @@\n-a\n+A"}
		bRow := Object{"file": "b.txt", "before": 2, "after": 2, "patch": "--- b.txt\n+++ b.txt\n@@ -1 +1 @@\n-b\n+B"}
		// Python str(row) is 96 bytes for each row above.
		got, err := versionDiffLimit(old, new, 95)
		if err != nil {
			t.Fatal(err)
		}
		vdSameJSON(t, got, Object{"changes": []any{}, "truncated": true})
		got, err = versionDiffLimit(old, new, 96)
		if err != nil {
			t.Fatal(err)
		}
		vdSameJSON(t, got, Object{"changes": []any{aRow}, "truncated": true})
		got, err = versionDiffLimit(old, new, 192)
		if err != nil {
			t.Fatal(err)
		}
		vdSameJSON(t, got, Object{"changes": []any{aRow, bRow}, "truncated": false})
	})
}

func TestVersionDiffGoTreeLimitAndErrors(t *testing.T) {
	old, new := t.TempDir(), t.TempDir()
	for i := 0; i <= versionTreeEntries; i++ {
		vdWrite(t, old, filepath.Join("many", "f"+string(rune('a'+i%26))+strings.Repeat("x", i/26)), nil, 0644)
	}
	if got, err := versionDiff(old, new); err == nil || got != nil {
		t.Fatalf("expected an inventory error, got %v, %v", got, err)
	}
	if _, err := versionDiff(filepath.Join(old, "missing"), new); err == nil {
		t.Fatal("missing directory did not fail")
	}
}

func TestVersionDiffGoPythonRepr(t *testing.T) {
	cases := map[string]string{
		"abc":                "'abc'",
		"a'b":                "\"a'b\"",
		"a\"b":               "'a\"b'",
		"a'\"b":              `'a\'"b'`,
		"\n\t\r\x00\x01\x7f": `'\n\t\r\x00\x01\x7f'`,
		"é中":                 "'é中'",
		"a\u2028b":           `'a\u2028b'`,
		"\u00a0\u0085":       `'\xa0\x85'`,
		"'\\":                `"'\\"`,
	}
	for input, want := range cases {
		var b strings.Builder
		writePythonString(&b, input)
		if b.String() != want {
			t.Fatalf("repr(%q) = %q, want %q", input, b.String(), want)
		}
	}
}
