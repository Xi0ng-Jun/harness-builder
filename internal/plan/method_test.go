package plan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func methodMap(files map[string]string) fstest.MapFS {
	result := fstest.MapFS{}
	for name, text := range files {
		result[name] = &fstest.MapFile{Data: []byte(text)}
	}
	return result
}

func defaultMethodFiles() fstest.MapFS {
	return methodMap(map[string]string{
		"method.toml": "protocol = 1\ntools = [\"run\", \"score\"]\n",
		"brief.md":    "Follow the instructions.\n",
	})
}

func TestLoadMethodResourcesParity(t *testing.T) {
	want := map[string]struct {
		id        string
		tools     []string
		templates []string
	}{
		"default": {
			id:        "1e8ae6caa9b6e49a1583a3b5bca4deb74d99bf9c0b31fe699934401175035b76",
			tools:     []string{"run", "score", "enter", "deliver", "status"},
			templates: []string{"brief.md"},
		},
		"research-v1": {
			id:        "7c22a4d5b52d5f9592119416a389187de2af545632097fb10f52cc6628c39afa",
			tools:     []string{"run", "score", "enter", "deliver", "status", "history", "compare", "diff", "restore", "run-many"},
			templates: []string{"brief.md", "progress.md"},
		},
		"research-v2": {
			id:        "3a7ea3713c576b4cb20a0eeeb7cb5ef9c08585ce71899e373e35d3a699cce7b0",
			tools:     []string{"run", "score", "enter", "deliver", "status", "history", "compare", "diff", "restore", "run-many", "save", "fallback", "researcher", "predictions", "worker"},
			templates: []string{"brief.md", "progress.md", "engineering.md", "researcher.md"},
		},
	}
	for name, expect := range want {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join("..", "..", "src", "harness_builder", "methods", name)
			method, err := LoadMethod(os.DirFS(root), name)
			if err != nil {
				t.Fatal(err)
			}
			if method["name"] != name || method["protocol"] != int64(1) || method["method_id"] != expect.id {
				t.Fatal(method)
			}
			tools, ok := method["tools"].([]any)
			if !ok || len(tools) != len(expect.tools) {
				t.Fatal(method["tools"])
			}
			for i, tool := range expect.tools {
				if tools[i] != tool {
					t.Fatalf("tool %d = %v, want %s", i, tools[i], tool)
				}
			}
			templates, ok := method["templates"].(Object)
			if !ok || len(templates) != len(expect.templates) {
				t.Fatal(method["templates"])
			}
			for _, file := range expect.templates {
				text, ok := templates[file].(string)
				raw, err := os.ReadFile(filepath.Join(root, file))
				if !ok || err != nil || text != string(raw) {
					t.Fatalf("template %s mismatch: %v", file, err)
				}
			}
			keys := make([]string, 0, len(templates))
			for key := range templates {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			wanted := slices.Clone(expect.templates)
			slices.Sort(wanted)
			if !slices.Equal(keys, wanted) {
				t.Fatal(keys, wanted)
			}
		})
	}
}

func TestLoadMethodInvalidData(t *testing.T) {
	for _, name := range []string{"", "other", "../default", "research-v99", "default "} {
		if _, err := LoadMethod(defaultMethodFiles(), name); err == nil || !strings.Contains(err.Error(), "unknown developer method") {
			t.Fatalf("name %q: %v", name, err)
		}
	}
	for label, resources := range map[string]fstest.MapFS{
		"missing toml": methodMap(map[string]string{"brief.md": "x"}),
		"missing template": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = [\"run\"]\n",
		}),
		"bad toml": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = [\n",
			"brief.md":    "x",
		}),
	} {
		if _, err := LoadMethod(resources, "default"); err == nil || !strings.Contains(err.Error(), "developer method \"default\":") {
			t.Fatalf("%s: %v", label, err)
		}
	}
	cases := map[string]fstest.MapFS{
		"empty toml": methodMap(map[string]string{
			"method.toml": "",
			"brief.md":    "x",
		}),
		"missing tools": methodMap(map[string]string{
			"method.toml": "protocol = 1\n",
			"brief.md":    "x",
		}),
		"missing protocol": methodMap(map[string]string{
			"method.toml": "tools = [\"run\"]\n",
			"brief.md":    "x",
		}),
		"extra key": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = [\"run\"]\nextra = \"x\"\n",
			"brief.md":    "x",
		}),
		"protocol two": methodMap(map[string]string{
			"method.toml": "protocol = 2\ntools = [\"run\"]\n",
			"brief.md":    "x",
		}),
		"protocol string": methodMap(map[string]string{
			"method.toml": "protocol = \"1\"\ntools = [\"run\"]\n",
			"brief.md":    "x",
		}),
		"protocol float": methodMap(map[string]string{
			"method.toml": "protocol = 1.0\ntools = [\"run\"]\n",
			"brief.md":    "x",
		}),
		"protocol bool": methodMap(map[string]string{
			"method.toml": "protocol = true\ntools = [\"run\"]\n",
			"brief.md":    "x",
		}),
		"tools empty": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = []\n",
			"brief.md":    "x",
		}),
		"tools string": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = \"run\"\n",
			"brief.md":    "x",
		}),
		"tools table": methodMap(map[string]string{
			"method.toml": "protocol = 1\n[tools]\nrun = true\n",
			"brief.md":    "x",
		}),
		"tools number": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = [1]\n",
			"brief.md":    "x",
		}),
		"tools empty item": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = [\"run\", \"\"]\n",
			"brief.md":    "x",
		}),
		"tools duplicate": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = [\"run\", \"run\"]\n",
			"brief.md":    "x",
		}),
		"blank template": methodMap(map[string]string{
			"method.toml": "protocol = 1\ntools = [\"run\"]\n",
			"brief.md":    " \t\n\r\v\f\u00a0\u2003\x1c",
		}),
	}
	for label, resources := range cases {
		t.Run(label, func(t *testing.T) {
			if _, err := LoadMethod(resources, "default"); err == nil || !strings.Contains(err.Error(), "invalid developer method resources") {
				t.Fatal(err)
			}
		})
	}
	badUTF8 := fstest.MapFS{
		"method.toml": {Data: []byte{0xff}},
		"brief.md":    {Data: []byte("x")},
	}
	if _, err := LoadMethod(badUTF8, "default"); err == nil || !strings.Contains(err.Error(), "method.toml") {
		t.Fatal(err)
	}
	badTemplateUTF8 := fstest.MapFS{
		"method.toml": {Data: []byte("protocol = 1\ntools = [\"run\"]\n")},
		"brief.md":    {Data: []byte{0xff}},
	}
	if _, err := LoadMethod(badTemplateUTF8, "default"); err == nil || !strings.Contains(err.Error(), "brief.md") {
		t.Fatal(err)
	}
	missingProgress := methodMap(map[string]string{
		"method.toml": "protocol = 1\ntools = [\"run\"]\n",
		"brief.md":    "x",
	})
	if _, err := LoadMethod(missingProgress, "research-v1"); err == nil || !strings.Contains(err.Error(), "progress.md") {
		t.Fatal(err)
	}
}

func TestLoadMethodIdentityUsesOnlyStaticResources(t *testing.T) {
	resources := defaultMethodFiles()
	original, err := LoadMethod(resources, "default")
	if err != nil {
		t.Fatal(err)
	}
	resources["session.json"] = &fstest.MapFile{Data: []byte(`{"dynamic":true}`)}
	if same, err := LoadMethod(resources, "default"); err != nil || same["method_id"] != original["method_id"] {
		t.Fatal(same, err)
	}
	resources["method.toml"] = &fstest.MapFile{Data: []byte("protocol = 1\ntools = [\"run\"]\n")}
	toolsChanged, err := LoadMethod(resources, "default")
	if err != nil || toolsChanged["method_id"] == original["method_id"] {
		t.Fatal(toolsChanged, err)
	}
	resources["method.toml"] = &fstest.MapFile{Data: []byte("protocol = 1\ntools = [\"run\", \"score\"]\n")}
	resources["brief.md"] = &fstest.MapFile{Data: []byte("New instructions.\n")}
	templateChanged, err := LoadMethod(resources, "default")
	if err != nil || templateChanged["method_id"] == original["method_id"] {
		t.Fatal(templateChanged, err)
	}
}
