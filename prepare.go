package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"harness-builder/internal/productinstall"
	"harness-builder/internal/site"
)

const prepareHelp = `hb-host [--json] [--site FILE] prepare [--local] [--apply]
  [--url-env NAME] [--key-env NAME] [--auth x-api-key|bearer] [--model MODEL]
  [--install] [--product NAME] [--runtime-dir DIR] [--from-dir DIR]

Preview host registration without running programs or contacting the model.
Use --apply to create a missing site. Existing files are never replaced.`

func prepareArgs(args []string) (site.Options, []string, bool) {
	var o site.Options
	for len(args) > 0 {
		switch {
		case args[0] == "--json":
			args = args[1:]
		case args[0] == "--site" && len(args) > 1:
			o.Site = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--site="):
			o.Site = strings.TrimPrefix(args[0], "--site=")
			args = args[1:]
		case args[0] == "prepare":
			return o, args[1:], true
		default:
			return o, nil, false
		}
	}
	return o, nil, false
}

func prepareCLI(o site.Options, args []string, machine bool) int {
	emit := func(data map[string]any, text string, code int) int {
		if machine {
			data["schema_version"] = 1
			if json.NewEncoder(os.Stdout).Encode(data) != nil {
				return 1
			}
		} else if code != 0 && data["site"] == nil {
			fmt.Fprintln(os.Stderr, "hb-host:", text)
		} else {
			fmt.Println(text)
		}
		return code
	}
	fail := func(message string) int {
		code := "REQUEST_REFUSED"
		for _, tag := range []string{"SITE_CONFLICT", "INTAKE_ONLY"} {
			if strings.HasPrefix(message, tag+":") {
				code = tag
			}
		}
		issue := map[string]any{"code": code, "message": message, "path": "prepare", "requires_user": false}
		return emit(map[string]any{"stage": "prepare", "ready": false, "issues": []any{issue}, "next_action": "resolve_issues"}, message, 1)
	}
	f := flag.NewFlagSet("prepare", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var install bool
	var productNames []string
	var runtimeDir, fromDir string
	f.BoolVar(&o.Local, "local", false, "")
	f.BoolVar(&o.Apply, "apply", false, "")
	f.BoolVar(&install, "install", false, "")
	f.StringVar(&o.Model, "model", "", "")
	f.StringVar(&o.Auth, "auth", "", "")
	f.StringVar(&o.Key, "key-env", "", "")
	f.StringVar(&o.URL, "url-env", "", "")
	f.StringVar(&runtimeDir, "runtime-dir", "", "")
	f.StringVar(&fromDir, "from-dir", "", "")
	f.Func("product", "", func(v string) error {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("empty product name")
		}
		productNames = append(productNames, v)
		return nil
	})
	bad := false
	pullImage := false
	for i, a := range args {
		if a == "-h" || a == "--help" {
			return emit(map[string]any{"help": prepareHelp}, prepareHelp, 0)
		}
		if a == "--pull-image" || strings.HasPrefix(a, "--pull-image=") {
			pullImage = true
			break
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") || strings.HasPrefix(a, "--apply=") || strings.HasPrefix(a, "--local=") || strings.HasPrefix(a, "--install=") || a == "--auth=" {
			bad = true
		}
		if slices.Contains([]string{"--model", "--url-env", "--key-env", "--auth", "--product", "--runtime-dir", "--from-dir"}, a) && (i+1 == len(args) || strings.HasPrefix(args[i+1], "--")) {
			bad = true
		}
	}
	if pullImage {
		msg := "Docker/container mode has been removed; --pull-image is no longer supported. Use --install for native host product runtimes."
		issue := map[string]any{"code": "USAGE_ERROR", "message": msg, "path": "argv", "requires_user": false}
		return emit(map[string]any{"stage": "arguments", "ready": false, "issues": []any{issue}, "next_action": "check_usage", "next_command": []string{"hb-host", "--help"}, "plan_id": nil, "evaluation_id": nil}, msg, 2)
	}
	if bad || f.Parse(args) != nil || f.NArg() != 0 || o.Auth != "" && o.Auth != "x-api-key" && o.Auth != "bearer" {
		msg := "Check command options; put --json before the command."
		issue := map[string]any{"code": "USAGE_ERROR", "message": msg, "path": "argv", "requires_user": false}
		return emit(map[string]any{"stage": "arguments", "ready": false, "issues": []any{issue}, "next_action": "check_usage", "next_command": []string{"hb-host", "--help"}, "plan_id": nil, "evaluation_id": nil}, msg, 2)
	}
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		return fail("INTAKE_ONLY: return to the original terminal for separate authorization.")
	}
	if install && len(productNames) == 0 {
		productNames = productinstall.Names()
	}
	if len(productNames) > 0 && o.Apply {
		o.ExtraProducts = map[string]string{}
		for _, name := range productNames {
			dest := ""
			if runtimeDir != "" {
				dest = filepath.Join(runtimeDir, name)
			} else {
				var err error
				dest, err = defaultProductDest(name)
				if err != nil {
					return fail(err.Error())
				}
			}
			if install {
				opts := productinstall.Options{Product: name, Dest: dest, FromDir: fromDir}
				if !machine {
					opts.Stream = os.Stderr
				}
				rec, err := productinstall.Install(opts)
				if err != nil {
					return fail(err.Error())
				}
				o.ExtraProducts[name] = rec.Dest
			} else {
				o.ExtraProducts[name] = dest
			}
		}
	}
	root, err := os.Getwd()
	if err != nil {
		return fail(err.Error())
	}
	data, err := site.Prepare(root, o)
	if err != nil {
		return fail(err.Error())
	}
	code := 0
	if data["ready"] != true {
		code = 1
	}
	return emit(data, site.Describe(data), code)
}
