package experiment

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEditableDirectoryBoundary(t *testing.T) {
	for _, name := range []string{"plugins/nested/new.py", "plugins2/file", "config/secret", "start", "plugins/link", "plugins/hard", "plugins/__pycache__/a"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name string) {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("content"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("config/settings.json")
			write("MANIFEST.md")
			if err := os.Mkdir(filepath.Join(root, "plugins"), 0700); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "plugins/link":
				if err := os.Symlink("../MANIFEST.md", filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			case "plugins/hard":
				if err := os.Link(filepath.Join(root, "MANIFEST.md"), filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			default:
				write(name)
			}
			expected := map[string]bool{"MANIFEST.md": false, "config": true, "config/settings.json": false, "plugins": true, "plugins/old.py": false}
			_, err := candidateTree(root, expected, []string{"config/settings.json", "plugins/"})
			if (err == nil) != (name == "plugins/nested/new.py") {
				t.Fatal(name, err)
			}
		})
	}
}
