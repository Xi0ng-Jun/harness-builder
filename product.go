package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/productinstall"
)

const productHelp = `hb-host [--json] product install <claude-code|codex|dsh> [--dest DIR] [--from-dir DIR] [--sha256 HEX]

Install a pinned built-in agent product runtime directly on the host without Docker.
Use --from-dir (or HB_PRODUCT_SOURCE_DIR) for offline installation from a prepared
runtime folder or tarball.`

func defaultProductDest(name string) (string, error) {
	if base := os.Getenv("XDG_DATA_HOME"); base != "" && filepath.IsAbs(base) {
		return filepath.Join(base, "harness-builder", "products", name), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "harness-builder", "products", name), nil
}

func productInstallCLI(args []string, machine bool) (int, bool) {
	if len(args) == 0 || args[0] != "product" {
		return 0, false
	}
	emit := func(data map[string]any, text string, code int) int {
		if machine {
			data["schema_version"] = 1
			if json.NewEncoder(os.Stdout).Encode(data) != nil {
				return 1
			}
		} else if code != 0 {
			fmt.Fprintln(os.Stderr, "hb-host:", text)
		} else {
			fmt.Println(text)
		}
		return code
	}
	usage := func(msg string) int {
		issue := map[string]any{"code": "USAGE_ERROR", "message": msg, "path": "argv", "requires_user": false}
		return emit(map[string]any{"stage": "arguments", "ready": false, "issues": []any{issue}, "next_action": "check_usage"}, msg, 2)
	}
	rest := args[1:]
	if len(rest) == 0 || rest[0] == "-h" || rest[0] == "--help" {
		return emit(map[string]any{"help": productHelp}, productHelp, 0), true
	}
	if rest[0] != "install" {
		return usage("Use: hb-host product install <claude-code|codex|dsh> [--dest DIR] [--from-dir DIR]"), true
	}
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		msg := "INTAKE_ONLY: product installation requires separate authorization."
		issue := map[string]any{"code": "INTAKE_ONLY", "message": msg, "path": "product", "requires_user": false}
		return emit(map[string]any{"stage": "product", "ready": false, "issues": []any{issue}, "next_action": "resolve_issues"}, msg, 1), true
	}
	var name, dest, fromDir, sha256Hex string
	for i := 1; i < len(rest); i++ {
		arg := rest[i]
		if arg == "-h" || arg == "--help" {
			return emit(map[string]any{"help": productHelp}, productHelp, 0), true
		}
		if !strings.HasPrefix(arg, "-") {
			if name != "" {
				return usage("Specify exactly one product name."), true
			}
			name = arg
			continue
		}
		key, val, inline := strings.Cut(arg, "=")
		if !inline {
			i++
			if i >= len(rest) || strings.HasPrefix(rest[i], "--") {
				return usage("Missing value for " + key), true
			}
			val = rest[i]
		}
		switch key {
		case "--dest":
			dest = val
		case "--from-dir":
			fromDir = val
		case "--sha256":
			sha256Hex = val
		default:
			return usage("Unknown option " + key), true
		}
	}
	if name == "" {
		return usage("Specify a product name: claude-code, codex, or dsh."), true
	}
	if dest == "" {
		var err error
		dest, err = defaultProductDest(name)
		if err != nil {
			issue := map[string]any{"code": "REQUEST_REFUSED", "message": err.Error(), "path": "product", "requires_user": false}
			return emit(map[string]any{"stage": "product", "ready": false, "issues": []any{issue}, "next_action": "resolve_issues"}, err.Error(), 1), true
		}
	}
	opts := productinstall.Options{
		Product: name,
		Dest:    dest,
		FromDir: fromDir,
		SHA256:  sha256Hex,
	}
	if !machine {
		opts.Stream = os.Stderr
	}
	rec, err := productinstall.Install(opts)
	if err != nil {
		issue := map[string]any{"code": "PRODUCT_INSTALL_FAILED", "message": err.Error(), "path": "product", "requires_user": false}
		return emit(map[string]any{"stage": "product", "ready": false, "issues": []any{issue}, "next_action": "resolve_issues"}, err.Error(), 1), true
	}
	verb := "Installed"
	if rec.Reused {
		verb = "Reused"
	}
	text := fmt.Sprintf("%s %s (%s) at %s\n\n%s", verb, rec.Product, rec.Version, rec.Dest, rec.SiteTOML)
	return emit(map[string]any{"stage": "product", "ready": true, "issues": []any{}, "receipt": rec, "next_action": "prepare"}, text, 0), true
}
