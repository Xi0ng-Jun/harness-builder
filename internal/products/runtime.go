package products

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// RuntimeProblem says what is wrong with runtimeDir as the installed runtime
// of d, or returns "" when its program is present and executable. Messages
// match runtime.py runtime_problem.
func RuntimeProblem(runtimeDir string, d Descriptor) string {
	info, err := os.Stat(runtimeDir)
	if err != nil || !info.IsDir() {
		return fmt.Sprintf("folder %s not found", runtimeDir)
	}
	entry := filepath.Join(runtimeDir, filepath.FromSlash(d.Program))
	info, err = os.Stat(entry)
	if err != nil || !info.Mode().IsRegular() || syscall.Access(entry, 1) != nil {
		return fmt.Sprintf("%s is missing or not executable", entry)
	}
	return ""
}

// CheckAdapter validates runtimeDir against the built-in product named by an
// adapter reference from [AdapterRef]. It is the native counterpart of
// site.Product.Check for products without a site-provided adapter folder.
func CheckAdapter(adapter, runtimeDir string) error {
	d, ok := FromAdapter(adapter)
	if !ok {
		return errors.New("unknown built-in product adapter")
	}
	if problem := RuntimeProblem(runtimeDir, d); problem != "" {
		return errors.New(problem)
	}
	return nil
}

// VersionCommand is the product's version probe with host paths.
func (d Descriptor) VersionCommand(runtimeDir string) []string {
	argv := []string{filepath.Join(runtimeDir, filepath.FromSlash(d.Program))}
	return append(argv, d.Version[1:]...)
}

// ProbeVersion runs the version command offline-style, with a scratch HOME and
// a minimal PATH, and returns the last non-empty output line (as product
// installation did). A zero timeout means 60 seconds.
func ProbeVersion(d Descriptor, runtimeDir string, timeout time.Duration) (string, error) {
	if problem := RuntimeProblem(runtimeDir, d); problem != "" {
		return "", errors.New(problem)
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	home, err := os.MkdirTemp("", "hb-version-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	argv := d.VersionCommand(runtimeDir)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var out bytes.Buffer
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = home, []string{"HOME=" + home, "PATH=/usr/bin:/bin"}, &out, &out
	runErr := cmd.Run()
	text := strings.TrimSpace(out.String())
	if runErr != nil || text == "" {
		detail := text
		if len(detail) > 200 {
			detail = detail[len(detail)-200:]
		}
		if detail == "" {
			detail = "no output"
		}
		return "", fmt.Errorf("%s version check failed (%s): %s", d.Name, strings.Join(d.Version, " "), detail)
	}
	lines := strings.Split(text, "\n")
	return strings.TrimSpace(lines[len(lines)-1]), nil
}
