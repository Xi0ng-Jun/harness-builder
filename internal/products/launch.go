package products

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Launch computes the solver plan of product from the process arguments the
// harness gave and the environment (see the package documentation). It reads
// the fixed settings file and inspects the harness but changes nothing.
func Launch(product string, args, env []string) (Plan, error) {
	if !Builtin(product) {
		return Plan{}, fmt.Errorf("unknown product %q; built-in products: %s", product, strings.Join(Names(), ", "))
	}
	e := newEnviron(env)
	path, err := absEnv(e, "HB_PRODUCT_SETTINGS")
	if err != nil {
		return Plan{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Plan{}, errors.New("cannot read the fixed settings file named by HB_PRODUCT_SETTINGS")
	}
	fixed, err := ParseFixed(raw)
	if err != nil {
		return Plan{}, err
	}
	return Solver(product, fixed, args, env)
}

// Solver computes the solver plan of product for already decoded fixed settings.
func Solver(product string, fixed Fixed, args, env []string) (Plan, error) {
	e := newEnviron(env)
	runtime, err := absEnv(e, "HB_PRODUCT_RUNTIME")
	if err != nil {
		return Plan{}, err
	}
	switch product {
	case "claude-code":
		return claudeSolver(fixed, runtime, args, e)
	case "codex":
		return codexSolver(fixed, runtime, args, e)
	case "dsh":
		return dshSolver(fixed, runtime, args, e)
	}
	return Plan{}, fmt.Errorf("unknown product %q; built-in products: %s", product, strings.Join(Names(), ", "))
}

// Develop computes the developer plan of product: the brief goes on stdin and
// the product runs from HB_DEVELOPER_RUNTIME.
func Develop(product string, args, env []string) (Plan, error) {
	e := newEnviron(env)
	switch product {
	case "claude-code":
		return claudeDeveloper(args, e)
	case "codex":
		return codexDeveloper(args, e)
	case "dsh":
		return dshDeveloper(args, e)
	}
	return Plan{}, fmt.Errorf("unknown product %q; built-in products: %s", product, strings.Join(Names(), ", "))
}

// absEnv is a required environment path that must be absolute.
func absEnv(e environ, key string) (string, error) {
	value, ok := e[key]
	if !ok || value == "" {
		return "", fmt.Errorf("missing %s", key)
	}
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("%s must be an absolute path", key)
	}
	return value, nil
}

func logsDir(e environ) (string, error) {
	logs, ok := e["HB_LOGS"]
	if !ok || logs == "" {
		return "", errors.New("missing HB_LOGS")
	}
	return logs, nil
}

// harnessDir is HB_HARNESS resolved like Python's Path.resolve(strict=True).
func harnessDir(e environ) (string, error) {
	if err := e.require("HB_HARNESS"); err != nil {
		return "", err
	}
	return resolveStrict(e["HB_HARNESS"])
}

func resolveStrict(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return "", fmt.Errorf("harness folder %s not found", path)
	}
	return abs, nil
}

// program is the product program name under runtime/bin.
func program(runtime, name string) string {
	return strings.TrimRight(runtime, "/") + "/bin/" + name
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// lexists is Python's Path.exists() or Path.is_symlink().
func lexists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func isLink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}
