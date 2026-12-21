package identity

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPlanEncoding(t *testing.T) {
	raw := `{"z": [1, -0, -0.0, 1e-4, 1e-5, 1e15, 1e16, 100000000000000000000000001], "a": {"<>&": "\u4e2d\u6587\u2028\u2029\t\n\u0001"},"b":[null,true,false]}`
	v, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	got, err := canonical(nil, v)
	want := `{"a":{"<>&":"中文` + "\u2028\u2029" + `\t\n\u0001"},"b":[null,true,false],"z":[1,0,-0.0,0.0001,1e-05,1000000000000000.0,1e+16,100000000000000000000000001]}`
	if err != nil || string(got) != want {
		t.Fatalf("%s %v", got, err)
	}
	for _, raw := range []string{`{"k":1,"\u006b":2}`, `[1] {}`, `{"x":NaN}`, `1e999`, string([]byte{'"', 255, '"'})} {
		v, err := Decode([]byte(raw))
		if err == nil {
			_, err = Digest(v)
		}
		if err == nil {
			t.Error("accepted", raw)
		}
	}
}

func TestSnapshotEncoding(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "文件")
	file := filepath.Join(dir, "\U00020000\t\x7f")
	for _, err := range []error{os.Mkdir(dir, 0700), os.WriteFile(file, []byte("abcdef"), 0700), os.Symlink("文件", filepath.Join(root, "link")), os.WriteFile(filepath.Join(root, "__pycache__"), nil, 0600)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	lines := fmt.Sprintf(`["l", "link", "\u6587\u4ef6"]
["d", "\u6587\u4ef6"]
["f", "\u6587\u4ef6/\ud840\udc00\t\u007f", true, "%x"]
`, sha256.Sum256([]byte("abcdef")))
	expected := fmt.Sprintf("%x", sha256.Sum256([]byte(lines)))
	got, err := Tree(root)
	if err != nil || got != expected {
		t.Fatal(got, expected, err)
	}
	if err = os.Chmod(file, 0400); err != nil {
		t.Fatal(err)
	}
	if got, err = Tree(root); err != nil || got == expected {
		t.Fatal("ignored executable bit", err)
	}
	if err = syscall.Mkfifo(filepath.Join(root, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Tree(root); err == nil {
		t.Fatal("accepted FIFO")
	}
	if _, err = Tree(filepath.Join(root, "link")); err == nil {
		t.Fatal("accepted linked root")
	}
}
