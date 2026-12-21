package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"harness-builder/internal/site"
)

const prepareHelp = `hb-host [--json] [--site FILE] prepare [--local] [--apply]
  [--url-env NAME] [--key-env NAME] [--auth x-api-key|bearer] [--model MODEL]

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
	f.BoolVar(&o.Local, "local", false, "")
	f.BoolVar(&o.Apply, "apply", false, "")
	f.StringVar(&o.Model, "model", "", "")
	f.StringVar(&o.Auth, "auth", "", "")
	f.StringVar(&o.Key, "key-env", "", "")
	f.StringVar(&o.URL, "url-env", "", "")
	bad := false
	for i, a := range args {
		if a == "-h" || a == "--help" {
			return emit(map[string]any{"help": prepareHelp}, prepareHelp, 0)
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") || strings.HasPrefix(a, "--apply=") || strings.HasPrefix(a, "--local=") || a == "--auth=" {
			bad = true
		}
		if slices.Contains([]string{"--model", "--url-env", "--key-env", "--auth"}, a) && (i+1 == len(args) || strings.HasPrefix(args[i+1], "--")) {
			bad = true
		}
	}
	if bad || f.Parse(args) != nil || f.NArg() != 0 || o.Auth != "" && o.Auth != "x-api-key" && o.Auth != "bearer" {
		msg := "Check command options; put --json before the command."
		issue := map[string]any{"code": "USAGE_ERROR", "message": msg, "path": "argv", "requires_user": false}
		return emit(map[string]any{"stage": "arguments", "ready": false, "issues": []any{issue}, "next_action": "check_usage", "next_command": []string{"hb-host", "--help"}, "plan_id": nil, "evaluation_id": nil}, msg, 2)
	}
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		return fail("INTAKE_ONLY: return to the original terminal for separate authorization.")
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
