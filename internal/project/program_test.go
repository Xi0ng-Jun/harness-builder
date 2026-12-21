package project

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestProgramInterface(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires project Python")
	}
	t.Setenv("HB_PROJECT_PYTHON", py)
	root, draft := prepared(t)
	a := draft["agent"].(Object)
	a["runtime"] = "app/main.py"
	const source = `import os
raise RuntimeError('must not execute')
os.getenv('APP_KEY', 'ignored')
os.environ.get('ALT_TOKEN')
os.environ['APP_MODEL']
os.getenv('APP_BASE_URL')
"os.getenv('OTHER_MODEL')"
`
	put(t, root, "app/main.py", source)
	parse := func() (*Project, error) {
		p, _, err := parseProject(root, "", encode(t, draft), 0, true)
		return p, err
	}
	p, err := parse()
	if err != nil || p == nil || !reflect.DeepEqual(p.Agent.Env, Object{"model": "APP_MODEL", "url": "APP_BASE_URL"}) {
		t.Fatal(p, err)
	}
	for _, bad := range []string{"  \n", "def oops("} {
		put(t, root, "app/main.py", bad)
		if _, err = parse(); err == nil {
			t.Fatal("accepted invalid source")
		}
	}
	put(t, root, "app/main.py", source)
	for _, link := range []func(string, string) error{os.Link, os.Symlink} {
		path := filepath.Join(root, "app/linked.txt")
		if err := link(filepath.Join(root, "answers/holdout/H01.json"), path); err != nil {
			t.Fatal(err)
		}
		a["files"] = []string{"app/linked.txt"}
		if _, err = parse(); err == nil {
			t.Fatal("linked dependency accepted")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProgramOptions(t *testing.T) {
	p := &Project{}
	p.Agent.Runtime = "app/entry.py"
	p.Agent.Editable = []string{"prompt"}
	for _, args := range [][]string{{}, {"{input}", "{prompt}"}, {"{prompt}", "{harness}", "{stdin}", "{stdout}"}, {"{prompt}", "{input}", "{output}", "--flag={secret}"}} {
		p.Agent.Args = args
		if err := p.programOptions(); err == nil || !strings.Contains(err.Error(), "ARGUMENTS_REQUIRED") {
			t.Fatal(args, err)
		}
	}
	p.Agent.Args = nil
	for _, env := range []Object{{"key": "secret"}, {"url": "X_URL", "key": "X_URL"}, {"other": "X_MODEL"}, {"model": 1}} {
		p.Agent.Env = env
		if err := p.programOptions(); err == nil {
			t.Fatal(env)
		}
	}
	p.Agent.Env = Object{}
	for _, dep := range []string{"other.py", "app/program.py", "app/run/"} {
		p.Agent.Files = []string{dep}
		if err := p.programOptions(); err == nil {
			t.Fatal(dep)
		}
	}
}
