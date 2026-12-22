package intake

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"harness-builder/internal/gateway"
	"harness-builder/internal/products"
	"harness-builder/internal/site"
	"harness-builder/internal/window"
)

func resolveLauncher(station *site.Site, override []string) ([]string, error) {
	if len(override) > 0 {
		return append([]string(nil), override...), nil
	}
	pkg, ok := station.Products["claude-code"]
	if !ok {
		return nil, errors.New("Register the Claude Code package with prepare --product claude-code, or use hb-host guide.")
	}
	desc, err := products.Lookup("claude-code")
	if err != nil {
		return nil, err
	}
	if problem := products.RuntimeProblem(pkg.Path, desc); problem != "" {
		return nil, fmt.Errorf("Register the Claude Code package with prepare --product claude-code, or use hb-host guide (%s).", problem)
	}
	return []string{filepath.Join(pkg.Path, filepath.FromSlash(desc.Program))}, nil
}

func developerEndpoint(station *site.Site, env map[string]string) (gateway.Endpoint, error) {
	keyEnv := station.ModelField("developer", "upstream_key_env")
	key := env[keyEnv]
	if key == "" {
		return gateway.Endpoint{}, fmt.Errorf("Set $%s in your terminal, not in the project or chat.", keyEnv)
	}
	rawURL := station.ModelField("developer", "upstream_url")
	upstreamURL, err := expandURL(rawURL, env)
	if err != nil {
		return gateway.Endpoint{}, err
	}
	prefix := ""
	if station.Models["developer_upstream_auth_header"] != nil || station.Models["developer_upstream_auth_prefix"] != nil {
		prefix = "developer_"
	}
	header, _ := station.Models[prefix+"upstream_auth_header"].(string)
	authPrefix, _ := station.Models[prefix+"upstream_auth_prefix"].(string)
	return gateway.Endpoint{URL: upstreamURL, Key: key, Header: header, Prefix: authPrefix}, nil
}

func readLine(in *os.File) (string, error) {
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func runTTYSession(ctx context.Context, dir string, argv, env []string, in, out, errOut *os.File, term string) (int, error) {
	state := saveTTY(in, out, errOut, term)
	clean := false
	var once sync.Once
	restore := func() {
		once.Do(func() {
			state.restore(out, clean)
		})
	}
	defer restore()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-runCtx.Done():
		}
	}()

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = errOut
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		restore()
		return 124, ErrExpired
	}
	if err == nil {
		clean = true
		restore()
		return 0, nil
	}
	restore()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return 1, err
}

// RunInteractive launches a host-side interactive intake session with a local
// metered gateway, scrubbed environment, deadline enforcement, and guaranteed
// terminal restoration.
func RunInteractive(opts Options) (int, error) {
	in := cmp.Or(opts.Stdin, os.Stdin)
	out := cmp.Or(opts.Stdout, os.Stdout)
	errOut := cmp.Or(opts.Stderr, os.Stderr)
	if !isTTY(in.Fd()) || !isTTY(out.Fd()) {
		return 1, errors.New("Use start in a terminal, or hb-host --json start for an external operator.")
	}
	dir := opts.Dir
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return 1, err
		}
	}
	env := envMap(opts.Env)
	siteHint := opts.Site
	if siteHint == "" && opts.Env != nil {
		siteHint = env["HB_SITE"]
	}
	sitePath, found, err := site.Find(dir, siteHint, false)
	if err != nil {
		return 1, err
	}
	if !found {
		return 1, errors.New("Run hb-host prepare --product claude-code first. See hb-host guide for setup.")
	}
	station, err := site.Load(sitePath)
	if err != nil {
		return 1, err
	}
	launcher, err := resolveLauncher(station, opts.Command)
	if err != nil {
		return 1, err
	}
	endpoint, err := developerEndpoint(station, env)
	if err != nil {
		return 1, err
	}
	model := cmp.Or(opts.Model, env["HB_INTAKE_MODEL"], env["ANTHROPIC_MODEL"], station.DefaultModel)
	if strings.TrimSpace(model) == "" {
		fmt.Fprint(out, "Intake model: ")
		model, err = readLine(in)
		if err != nil {
			return 1, err
		}
	}
	requests := opts.Requests
	if requests == 0 {
		requests = DefaultRequests
	}
	if strings.TrimSpace(model) == "" || requests < 1 {
		return 1, errors.New("Specify a model and a positive intake request limit.")
	}
	limit, err := parseLimit(opts.TimeLimit)
	if err != nil {
		return 1, err
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	deadline := now().Unix() + int64(limit.Seconds())
	if raw := env["HB_INTAKE_DEADLINE"]; raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && window.Valid(n) {
			deadline = window.Earlier(deadline, n)
		}
	}
	u, _ := url.Parse(endpoint.URL)
	fmt.Fprintf(out, "Host intake: %s\nSite: %s\nAgent: %s\nService: %s / %s\n", dir, sitePath, launcher[0], u.Hostname(), model)
	fmt.Fprintf(out, "Up to %d intake requests. Stop by %s (including handoff).\n", requests, window.Text(deadline))
	fmt.Fprintln(out, "Manual permissions: stay available for prompts. Waiting counts toward the time limit.")
	fmt.Fprintln(out, "Use only in a trusted directory. This is an interactive host agent, not a sandbox.")
	fmt.Fprintln(out, "It can read project files, send context to the service and request local changes. No experiment authorized.")
	if !opts.SkipConfirm {
		fmt.Fprint(out, "Trust this project and site, and authorize intake model calls? [y/N] ")
		ans, err := readLine(in)
		if err != nil {
			return 1, err
		}
		ans = strings.ToLower(ans)
		if ans != "y" && ans != "yes" {
			return 0, nil
		}
	}
	tmpDir, err := os.MkdirTemp("", "hb-intake-")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmpDir)

	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(deadline, 0))
	defer cancel()

	gw, err := gateway.New(gateway.Config{
		Lifetime: ctx,
		Solver:   endpoint,
		Listen:   "127.0.0.1:0",
		Timeout:  120,
	})
	if err != nil {
		return 1, err
	}
	gw.SetDeadline(time.Unix(deadline, 0))
	caps := gateway.Caps{"requests": int64(requests)}
	gw.SetCaps("intake", caps)
	gwURL, err := gw.Start()
	if err != nil {
		return 1, err
	}
	defer gw.Stop()

	token, err := gw.Issue("intake", "intake", model, caps, "solver")
	if err != nil {
		return 1, err
	}
	defer func() {
		usage, cerr := gw.CloseKey(token, 0)
		var count int64
		if cerr == nil {
			count, _ = usage["requests"].(int64)
		}
		fmt.Fprintf(out, "Intake requests: %d. No run or exam authorized by start.\n", count)
	}()

	childEnv := buildChildEnv(env, station.Models, gwURL, token, model, sitePath, tmpDir, deadline)
	request := cmp.Or(opts.Request, defaultRequest)
	argv := append(append([]string(nil), launcher...), "--bare", "--model", model, "--permission-mode", "default", "--setting-sources", "user")
	if opts.Instructions != "" {
		argv = append(argv, "--append-system-prompt", opts.Instructions)
	}
	argv = append(argv, opts.ExtraArgs...)
	argv = append(argv, "Intake request: "+request)

	code, err := runTTYSession(ctx, dir, argv, childEnv, in, out, errOut, env["TERM"])
	if errors.Is(err, ErrExpired) {
		if _, statErr := os.Stat(filepath.Join(dir, "project.toml")); statErr == nil {
			fmt.Fprintln(out, "Intake timed out. Review progress with hb-host plan.")
		} else {
			fmt.Fprintln(out, "Intake timed out. No project.toml here. Review local files before starting again.")
		}
	}
	return code, err
}
