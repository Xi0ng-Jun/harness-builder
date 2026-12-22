package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/distribution"
	"harness-builder/internal/products"
)

type site struct {
	Backend         string            `json:"backend"`
	Tasks           string            `json:"tasks_dir"`
	Artifacts       map[string]string `json:"native_artifacts"`
	Runtime         string            `json:"product_runtime"`
	ProductName     string            `json:"product_name"`
	HostExe         string            `json:"host_executable"`
	ProductSettings string            `json:"product_settings"`
	Solver          []string          `json:"native_solver"`
	Command         []string          `json:"file_command"`
	Program         *PairedProgram    `json:"paired_program"`
}

type task struct {
	site
	path, artifact, python, out, sceneDir string
}

func read(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func dump(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0600)
}

func load() (task, error) {
	var t task
	if err := read("site.json", &t.site); err != nil {
		return t, err
	}
	id := os.Getenv("HB_TASK")
	t.artifact = t.Artifacts[id]
	if t.Backend != "trusted-native" || t.Tasks != "tasks" || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`).MatchString(id) || !regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`).MatchString(t.artifact) {
		return t, errors.New("not a trusted native task")
	}
	here, err := os.Getwd()
	if err != nil {
		return t, err
	}
	t.path = filepath.Join(here, t.Tasks, id)
	if t.Runtime == "runtime" {
		t.Runtime = filepath.Join(here, t.Runtime)
	}
	if p, err := filepath.EvalSymlinks(t.path); err != nil || p != t.path {
		return t, errors.New("unexpected task directory")
	}
	t.sceneDir = here
	t.python = distribution.Python()
	t.out = os.Getenv("HB_OUT")
	return t, nil
}

func childEnv(tmp string) ([]string, error) {
	home := filepath.Join(tmp, "home")
	if err := os.Mkdir(home, 0700); err != nil {
		return nil, err
	}
	return []string{"HOME=" + home, "TMPDIR=" + tmp, "PATH=" + os.Getenv("PATH"), "PYTHONNOUSERSITE=1", "PYTHONUTF8=1", "PYTHONDONTWRITEBYTECODE=1"}, nil
}

func (t task) productVersion(tmp string) error {
	if t.Program != nil {
		return t.checkEntry(tmp)
	}
	var desc struct {
		Version []string `json:"version_command"`
	}
	if err := read("product.json", &desc); err != nil {
		return err
	}
	if len(desc.Version) == 0 {
		return errors.New("missing version command")
	}
	rel, ok := strings.CutPrefix(desc.Version[0], "/opt/hb/product/")
	if !ok || !filepath.IsLocal(rel) {
		return errors.New("invalid version command")
	}
	env, err := childEnv(tmp)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(t.Runtime, rel), desc.Version[1:]...)
	if len(t.Command) != 0 {
		env = append(env, "PATH=/bin:/usr/bin")
	}
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = tmp, env, os.Stdout, os.Stderr
	return cmd.Run()
}

func (t task) qualify() error {
	result := map[string]any{"backend": "trusted-native", "isolation": false, "passed": false}
	fail := func(step string, err error) error {
		fmt.Fprintln(os.Stderr, err)
		result["step"], result["error"], result["log"] = step, "native verification failed", filepath.Join(t.out, "qualify.stderr")
		return dump(filepath.Join(t.out, "result.json"), result)
	}
	tmp, err := os.MkdirTemp("", "hb-qualify-")
	if err != nil {
		return fail("reference", err)
	}
	defer os.RemoveAll(tmp)
	ref := os.Getenv("HB_REFERENCE_PRODUCT")
	for _, s := range []struct{ name, product string }{{"reference", ref}, {"nop", tmp}, {"replay", ref}, {"wrong", os.Getenv("HB_WRONG_PRODUCT")}} {
		value, err := t.score(s.product, os.Stderr)
		if err != nil {
			return fail(s.name, err)
		}
		result[s.name] = value
	}
	if err = t.productVersion(tmp); err != nil {
		return fail("product", err)
	}
	result["product"], result["passed"] = "ok", true
	return dump(filepath.Join(t.out, "result.json"), result)
}

func (t task) privateScore() (int, error) {
	dir := os.Getenv("HB_PRIVATE_SCORE")
	if dir == "" {
		return 1, errors.New("missing private score folder")
	}
	log, err := os.OpenFile(filepath.Join(dir, "grader.log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 1, err
	}
	defer log.Close()
	value, err := t.score(os.Getenv("HB_PRODUCT"), log)
	if err == nil {
		err = dump(filepath.Join(t.out, "score.json"), map[string]json.Number{"score": value})
	}
	if err != nil {
		fmt.Fprintln(log, err)
		return 1, nil
	}
	return 0, nil
}

func decodeObjectNum(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func atomicDump(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err = f.Write(append(b, '\n')); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err = f.Chmod(0600); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err = f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func invalid() (int, error) {
	var s site
	_ = read("site.json", &s)
	siteMap, _ := decodeObjectNum("site.json")
	var waitShare any
	if siteMap != nil {
		waitShare = siteMap["gateway_wait_share_max"]
	}
	folder := os.Getenv("HB_RUN")
	metaMap, err := decodeObjectNum(filepath.Join(folder, "out/meta.json"))
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("Missing native execution or gateway receipt")
		return 10, nil
	}
	if err != nil {
		return 1, err
	}
	if raw, present := metaMap["collection_status"]; present {
		status, ok := raw.(string)
		if !ok {
			fmt.Println("invalid submission collection status")
			return 10, nil
		}
		switch status {
		case "pending":
			fmt.Println("submission collection was not finalized")
			return 10, nil
		case "failed":
			msg, _ := metaMap["collection_error"].(string)
			if msg == "" {
				msg = "unknown error"
			}
			fmt.Println("submission collection failed: " + msg)
			return 10, nil
		case "not_started", "collected", "missing":
		default:
			fmt.Println("invalid submission collection status")
			return 10, nil
		}
	}
	if runRes, rerr := decodeObjectNum(filepath.Join(folder, "run_result.json")); rerr == nil {
		if timedOut, ok := runRes["timed_out"]; ok {
			metaMap["timed_out"] = timedOut
		}
		if elapsed, ok := runRes["elapsed_seconds"]; ok {
			metaMap["elapsed_seconds"] = elapsed
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return 1, rerr
	}
	noModel := os.Getenv("HB_NO_MODEL") == "1"
	if s.ProductName != "" {
		metaMap["isolation_passed"] = true
		if s.ProductSettings != "" {
			if fixed, ferr := decodeObjectNum(s.ProductSettings); ferr == nil {
				if m, ok := fixed["model"].(string); ok && m != "" {
					metaMap["model"] = m
				}
				if st, ok := fixed["settings"].(map[string]any); ok {
					metaMap["settings"] = st
				} else {
					metaMap["settings"] = map[string]any{}
				}
			}
		}
		var usageMap map[string]any
		if !noModel {
			usageMap, err = decodeObjectNum(filepath.Join(folder, "usage.json"))
			if errors.Is(err, os.ErrNotExist) {
				fmt.Println("Missing native execution or gateway receipt")
				return 10, nil
			}
			if err != nil {
				return 1, err
			}
		}
		desc, err := products.Lookup(s.ProductName)
		if err != nil {
			return 1, err
		}
		reason, err := products.Issue(metaMap, usageMap, desc.Settings, waitShare, noModel)
		if err != nil {
			return 1, err
		}
		if reason != "" {
			fmt.Println(reason)
			return 10, nil
		}
		return 0, nil
	}
	// A run without model access is valid once the solver started; there is
	// no model accounting to check (the original invalid rule).
	if started, ok := metaMap["agent_started"]; ok && started != true {
		fmt.Println("solver did not start")
		return 10, nil
	}
	if noModel {
		return 0, nil
	}
	usageMap, err := decodeObjectNum(filepath.Join(folder, "usage.json"))
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("Missing native execution or gateway receipt")
		return 10, nil
	}
	if err != nil {
		return 1, err
	}
	reason, err := products.OrdinaryIssue(metaMap, usageMap, waitShare)
	if err != nil {
		return 1, err
	}
	if reason != "" {
		fmt.Println(reason)
		return 10, nil
	}
	return 0, nil
}

func (t task) execute(solve bool, argv []string) (int, error) {
	tmp, err := os.MkdirTemp("", "hb-task-")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmp)
	env, err := childEnv(tmp)
	if err != nil {
		return 1, err
	}
	work := filepath.Join(tmp, "work")
	if solve {
		work = filepath.Join(t.out, "workdir")
		argv = t.Solver
		if len(t.Command) > 0 {
			if !filepath.IsLocal(t.Command[0]) {
				return 1, errors.New("invalid file program path")
			}
			argv = []string{filepath.Join(t.Runtime, t.Command[0])}
			for _, arg := range t.Command[1:] {
				argv = append(argv, strings.ReplaceAll(arg, "{harness}", os.Getenv("HB_HARNESS")))
			}
		}
		if len(argv) == 0 {
			argv = []string{filepath.Join(os.Getenv("HB_HARNESS"), "start")}
		}
		for _, k := range []string{"HB_MODEL_URL", "HB_MODEL_KEY", "HB_MODEL", "HB_HARNESS"} {
			v, ok := os.LookupEnv(k)
			if !ok {
				return 1, fmt.Errorf("missing %s", k)
			}
			env = append(env, k+"="+v)
		}
		if t.Program != nil {
			argv, env, err = t.programCommand(env)
			if err != nil {
				return 1, err
			}
		} else if len(t.Command) > 0 {
			env = append(env, "PATH=/bin:/usr/bin", "HB_PRODUCT_RUNTIME="+t.Runtime)
		} else if t.HostExe != "" {
			env = append(env, "PATH=/usr/bin:/bin", "HB_HOST="+t.HostExe, "HB_PRODUCT_RUNTIME="+t.Runtime,
				"HB_PRODUCT_SETTINGS="+filepath.Join(t.sceneDir, t.ProductSettings))
		} else {
			env = append(env, "HB_PYTHON="+t.python, "HB_LAUNCHER="+filepath.Join(filepath.Dir(filepath.Dir(t.path)), "launch.py"), "HB_PRODUCT_RUNTIME="+t.Runtime)
		}
		env = append(env, "HB_LOGS="+t.out, "HB_ARTIFACT="+t.artifact)
	} else {
		env = append(env, "HB_WORK="+os.Getenv("HB_WORK"))
	}
	if len(argv) == 0 {
		return 1, errors.New("missing task command")
	}
	if err = os.Mkdir(work, 0700); err != nil {
		return 1, err
	}
	if err = os.CopyFS(work, os.DirFS(filepath.Join(t.path, "environment"))); err != nil {
		return 1, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = work, env, os.Stdout, os.Stderr
	if solve {
		path := filepath.Join(t.path, "instruction.md")
		if t.redirects("{stdin}") {
			path = filepath.Join(work, "input.txt")
		}
		input, err := os.Open(path)
		if err != nil {
			return 1, err
		}
		defer input.Close()
		cmd.Stdin = input
		if t.redirects("{stdout}") {
			output, err := os.OpenFile(filepath.Join(work, t.artifact), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
			if err != nil {
				return 1, err
			}
			defer output.Close()
			cmd.Stdout = output
		}
	}
	metaPath := filepath.Join(t.out, "meta.json")
	var initialMeta map[string]any
	if solve {
		initialMeta = map[string]any{"backend": "trusted-native", "isolation_passed": false, "agent_started": true, "model": os.Getenv("HB_MODEL"), "submitted": false, "collection_status": "pending"}
		if t.ProductSettings != "" {
			if fixed, ferr := decodeObjectNum(filepath.Join(t.sceneDir, t.ProductSettings)); ferr == nil {
				if st, ok := fixed["settings"].(map[string]any); ok {
					initialMeta["settings"] = st
				} else {
					initialMeta["settings"] = map[string]any{}
				}
			}
		}
		// Record the start before the solver can run: a product launch failure
		// writes its own marker during the run and must not be overwritten.
		if derr := atomicDump(metaPath, initialMeta); derr != nil {
			return 1, derr
		}
	}
	if err = cmd.Start(); err != nil {
		if solve {
			initialMeta["agent_started"] = false
			initialMeta["start_error"] = err.Error()
			initialMeta["collection_status"] = "not_started"
			_ = atomicDump(metaPath, initialMeta)
		}
		return 1, err
	}
	code := 0
	if err = cmd.Wait(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return 1, err
		}
		code = exit.ExitCode()
		if code < 0 {
			code = -int(exit.Sys().(syscall.WaitStatus).Signal())
		}
	}
	// Collection and the final metadata write belong to the parent-controlled
	// finalize step so a timeout kill cannot lose an already written answer.
	return code, nil
}

// finalize publishes the solver's declared artifact once, after the writer
// process has stopped, and records an explicit collection outcome.
func (t task) finalize(exitArg string) error {
	metaPath := filepath.Join(t.out, "meta.json")
	meta, err := decodeObjectNum(metaPath)
	if errors.Is(err, os.ErrNotExist) {
		meta = map[string]any{"backend": "trusted-native", "isolation_passed": false, "agent_started": false, "submitted": false}
	} else if err != nil {
		return err
	}
	if exitArg != "" {
		code, perr := strconv.Atoi(exitArg)
		if perr != nil {
			return errors.New("invalid worker exit code")
		}
		meta["exit_code"] = code
	}
	if meta["agent_started"] != true || meta["launch_failed"] == true {
		meta["collection_status"] = "not_started"
		meta["submitted"] = false
		delete(meta, "collection_error")
		return atomicDump(metaPath, meta)
	}
	present, cerr := collect(filepath.Join(t.out, "workdir"), []string{t.artifact}, filepath.Join(t.out, "artifacts/work", t.artifact))
	switch {
	case cerr != nil:
		meta["collection_status"] = "failed"
		meta["collection_error"] = cerr.Error()
		meta["submitted"] = false
		if werr := atomicDump(metaPath, meta); werr != nil {
			return errors.Join(fmt.Errorf("submission collection failed: %w", cerr), fmt.Errorf("cannot record submission state: %w", werr))
		}
		return fmt.Errorf("submission collection failed: %w", cerr)
	case present:
		meta["collection_status"] = "collected"
		meta["submitted"] = true
		delete(meta, "collection_error")
	default:
		meta["collection_status"] = "missing"
		meta["submitted"] = false
		delete(meta, "collection_error")
	}
	if err = atomicDump(metaPath, meta); err != nil {
		return fmt.Errorf("cannot record submission state: %w", err)
	}
	return nil
}

func Run(args []string) (int, error) {
	t, err := load()
	if err != nil {
		return 1, err
	}
	switch args[0] {
	case "invalid":
		return invalid()
	case "enter":
		return t.execute(false, args[1:])
	}
	if t.out == "" {
		return 1, errors.New("missing task output folder")
	}
	switch args[0] {
	case "run":
		return t.execute(true, nil)
	case "finalize":
		return 0, t.finalize(os.Getenv("HB_EXIT_CODE"))
	case "score":
		return t.privateScore()
	case "qualify":
		return 0, t.qualify()
	}
	return 1, errors.New("unknown native operation")
}
