package legacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"harness-builder/internal/gateway"
	"harness-builder/internal/hbclient"
	"harness-builder/internal/legacystate"
	"harness-builder/internal/opsserver"
)

// DevelopOptions configures a legacy development session.
type DevelopOptions struct {
	Sandbox    string
	Materials  []string
	Executable string
}

// Develop runs one host-native development session backed by opsserver and hbclient.
func Develop(ctx context.Context, s *legacystate.State, opts DevelopOptions) (Object, error) {
	if opts.Sandbox == "container" || opts.Sandbox == "docker" {
		return nil, errors.New("Docker/container sandbox has been removed; use --sandbox local")
	}
	if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("set HB_TRUSTED_NATIVE=1 to allow host execution")
	}
	if prev, err := s.Last("exam_started"); err != nil {
		return nil, err
	} else if prev != nil {
		return nil, errors.New("an exam has been started in this state directory")
	}
	if len(opts.Materials) > 0 {
		if _, err := legacystate.AddMaterials(s, opts.Materials, "develop"); err != nil {
			return nil, err
		}
	}
	sc := s.Scenario
	if sc == nil {
		return nil, errors.New("scenario is required")
	}
	devCmd := stringSlice(sc.Developer["command"])
	if len(devCmd) == 0 {
		return nil, errors.New("scenario developer.command is required for legacy develop")
	}
	sessionID := fmt.Sprintf("s%d", time.Now().UnixNano())
	sessionDir := filepath.Join(s.Root, "sessions", sessionID)
	workspace := filepath.Join(s.Root, "workspace")
	harnessDir := filepath.Join(workspace, "harness")
	opsDir := filepath.Join(sessionDir, "ops")
	binDir := filepath.Join(sessionDir, "bin")
	homeDir := filepath.Join(sessionDir, "home")
	for _, d := range []string{sessionDir, workspace, opsDir, binDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	if _, err := os.Lstat(harnessDir); errors.Is(err, os.ErrNotExist) {
		if err := copyDir(legacystate.VersionPath(s, "v0"), harnessDir); err != nil {
			return nil, err
		}
	}
	exe := opts.Executable
	if exe == "" {
		exe, _ = os.Executable()
	}
	if exe != "" {
		_ = hbclient.Install(binDir, exe)
	}
	var gw *gateway.Gateway
	var gwURL, solverModel, devKey string
	cfg, m, err := gatewayConfig(s, ctx)
	if err == nil && cfg.Solver.Key != "" && cfg.Solver.URL != "" {
		gw, err = gateway.New(cfg)
		if err != nil {
			return nil, err
		}
		gwURL, err = gw.Start()
		if err != nil {
			return nil, err
		}
		defer gw.Stop()
		solverModel = m
		devKey, err = gw.Issue("developer/"+sessionID, "dev", solverModel, nil, "developer")
		if err != nil {
			return nil, err
		}
	}
	handler := opsserver.HandlerFunc(func(hctx context.Context, op string, args map[string]any) (map[string]any, error) {
		switch op {
		case "status":
			return Status(s)
		case "save":
			meta, err := legacystate.SaveHarness(s, harnessDir, "saved by developer")
			return meta, err
		case "run":
			task, _ := args["task"].(string)
			if !slices.Contains(sc.Practice, task) {
				return nil, fmt.Errorf("expected a practice task, got %q", task)
			}
			ver, _ := args["version"].(string)
			if ver == "" {
				meta, err := legacystate.SaveHarness(s, harnessDir, "auto-save")
				if err != nil {
					return nil, err
				}
				ver, _ = meta["version"].(string)
			}
			return runOneTask(hctx, s, gw, gwURL, solverModel, "dev", ver, task, 1)
		case "deliver":
			ver, _ := args["version"].(string)
			if ver == "" {
				meta, err := legacystate.SaveHarness(s, harnessDir, "deliver-save")
				if err != nil {
					return nil, err
				}
				ver, _ = meta["version"].(string)
			}
			meta := Object{"version": ver}
			return meta, s.Append("delivery_designated", meta)
		case "history":
			recs, err := s.Entries()
			if err != nil {
				return nil, err
			}
			rows := make([]any, 0, len(recs))
			for _, r := range recs {
				var obj Object
				_ = json.Unmarshal(r.Data, &obj)
				rows = append(rows, Object{"seq": r.Seq, "kind": r.Kind, "data": obj})
			}
			return Object{"records": rows}, nil
		default:
			return nil, fmt.Errorf("unsupported operation %q", op)
		}
	})
	srv := opsserver.NewDirServer(opsDir, handler, opsserver.WithPollInterval(25*time.Millisecond), opsserver.WithEventSink(func(ev opsserver.Event) {
		_ = s.Append(ev.Kind, Object{"id": ev.ID, "op": ev.Op, "ok": ev.OK, "error": ev.Error})
	}))
	if err := srv.Start(ctx); err != nil {
		if gw != nil && devKey != "" {
			_, _ = gw.CloseKey(devKey, 0)
		}
		return nil, err
	}
	devSeconds := numFloat(sc.Limits, "dev_seconds", 600)
	childCtx, cancel := context.WithTimeout(ctx, time.Duration(devSeconds*float64(time.Second)))
	defer cancel()
	if err := s.Append("dev_session_started", Object{"session": sessionID, "sandbox": "local", "command": devCmd}); err != nil {
		srv.Stop()
		if gw != nil && devKey != "" {
			_, _ = gw.CloseKey(devKey, 0)
		}
		return nil, err
	}
	cmd := exec.CommandContext(childCtx, devCmd[0], devCmd[1:]...)
	cmd.Dir = workspace
	cmd.Env = []string{
		"PATH=" + binDir + ":/usr/bin:/bin",
		"HOME=" + homeDir,
		"HB_OPS=" + opsDir,
		"HB_WORKSPACE=" + workspace,
		"HB_MATERIALS=" + filepath.Join(s.Root, "materials"),
		"HB_MODEL_URL=" + gwURL,
		"HB_MODEL_KEY=" + devKey,
		"HB_MODEL=" + solverModel,
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	start := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(start).Seconds()
	srv.Stop()
	if gw != nil && devKey != "" {
		_, _ = gw.CloseKey(devKey, 5*time.Second)
	}
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	rec := Object{"session": sessionID, "exit_code": exitCode, "seconds": elapsed, "timed_out": errors.Is(childCtx.Err(), context.DeadlineExceeded)}
	if runErr != nil {
		rec["error"] = runErr.Error()
	}
	if err := s.Append("dev_session_finished", rec); err != nil {
		return nil, err
	}
	return rec, runErr
}
