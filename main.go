// Native Linux entry point. Resolve the private engine relative to the real
// executable, never the shell's working directory or an ambient Python.
package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

var version = "dev"

//go:embed src/harness_builder/examples/tickets
var examples embed.FS

const help = `hb-host [--json] COMMAND [OPTIONS]

  system                     Inspect the host and bundled engine
  new NAME --example tickets Create a sample project without overwriting files
  prepare --local --apply    Register this installation for the project
  connect                    Preview project inputs and grading rules
  optimize --test            Validate known answers without model calls
  optimize --accept-plan ID  Run an approved optimization
  status | results           Inspect progress or delivery
  help                       Show all engine commands

Trusted projects only. Programs run as your user, with host files and network
access. No isolation. Review code before setting HB_TRUSTED_NATIVE=1.`

func create(name string) (string, error) {
	if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`).MatchString(name) {
		return "", fmt.Errorf("choose a simple directory name")
	}
	if _, err := os.Lstat("project.toml"); !os.IsNotExist(err) {
		return "", fmt.Errorf("create the example outside an existing project")
	}
	dest, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	files, err := fs.Sub(examples, "src/harness_builder/examples/tickets")
	if err != nil {
		return "", err
	}
	if err = os.Mkdir(dest, 0700); err != nil {
		return "", err
	}
	return dest, os.CopyFS(dest, files)
}

func run(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	python := filepath.Join(filepath.Dir(exe), "runtime/bin/python3")
	cmd := args
	machine := len(cmd) > 0 && cmd[0] == "--json"
	if machine {
		cmd = cmd[1:]
	}
	output := func(data map[string]any, text string) error {
		if machine {
			data["schema_version"] = 1
			return json.NewEncoder(os.Stdout).Encode(data)
		}
		_, err := fmt.Println(text)
		return err
	}
	if len(cmd) == 1 {
		switch cmd[0] {
		case "--version", "-V":
			return output(map[string]any{"version": version}, "hb-host "+version)
		case "--help", "-h":
			return output(map[string]any{"help": help}, help)
		case "help":
			args = []string{"--help"}
		case "system":
			kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
			release := strings.TrimSpace(string(kernel))
			ready := syscall.Access(python, 1) == nil
			data := map[string]any{"stage": "system", "version": version, "arch": runtime.GOARCH,
				"os": runtime.GOOS, "kernel": release, "runtime": python, "runtime_present": ready,
				"isolation": false, "backend": "trusted-native", "glibc_target": "2.17"}
			return output(data, fmt.Sprintf("%s/%s %s | glibc target 2.17 | no isolation\nEngine present: %t (%s)", runtime.GOOS, runtime.GOARCH, release, ready, python))
		}
	}
	if (len(cmd) == 2 && !strings.HasPrefix(cmd[1], "-") || len(cmd) == 4 && cmd[2] == "--example" && cmd[3] == "tickets") && cmd[0] == "new" {
		dir, err := create(cmd[1])
		if err != nil {
			return err
		}
		return output(map[string]any{"stage": "new", "created": true, "cwd": dir, "ready": false, "issues": []string{}, "next_action": "connect", "next_command": []string{"hb-host", "connect"}}, "Created "+dir+". Next: cd "+cmd[1]+" && hb-host prepare --local --apply")
	}
	os.Setenv("PATH", filepath.Dir(python)+":"+os.Getenv("PATH"))
	os.Unsetenv("PYTHONHOME")
	os.Unsetenv("PYTHONPATH")
	os.Setenv("PYTHONNOUSERSITE", "1")
	os.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	return syscall.Exec(python, append([]string{python, "-I", "-B", "-X", "utf8", "-m", "harness_builder"}, args...), os.Environ())
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		if len(os.Args) > 1 && os.Args[1] == "--json" {
			json.NewEncoder(os.Stdout).Encode(map[string]any{"schema_version": 1, "stage": "native", "ready": false, "issues": []any{map[string]string{"message": err.Error()}}, "next_action": "resolve_issues"})
		} else {
			fmt.Fprintln(os.Stderr, "hb-host:", err)
		}
		os.Exit(1)
	}
}
