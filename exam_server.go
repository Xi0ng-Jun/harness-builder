package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"harness-builder/internal/examserver"
	"harness-builder/internal/plan"
)

func examServerCLI(args []string, given string, jsonMode bool) (int, bool) {
	if len(args) == 0 || args[0] != "exam-server" {
		return 0, false
	}
	emit := func(obj plan.Object, text string, code int) int {
		if jsonMode {
			obj["schema_version"] = 1
			_ = json.NewEncoder(os.Stdout).Encode(obj)
		} else if code != 0 {
			fmt.Fprintln(os.Stderr, "hb-host exam-server:", text)
		} else {
			fmt.Println(text)
		}
		return code
	}
	fail := func(msg string, code int) int {
		return emit(plan.Object{"stage": "exam_server", "ready": false, "issues": []plan.Object{plan.Issue("EXAM_SERVER", "exam-server", msg)}}, msg, code)
	}
	if len(args) < 2 {
		return fail("Use exam-server <init|key|pack|export-public|grant|approve|status|serve|stdio> ...", 2), true
	}
	sub := args[1]
	fs := flag.NewFlagSet("exam-server "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	storeDir := fs.String("store", "", "")
	projectDir := fs.String("project", "", "")
	packID := fs.String("pack", "", "")
	outDir := fs.String("out", "", "")
	backend := fs.String("backend", "", "")
	grantID := fs.String("grant", "", "")
	tokenFile := fs.String("token-file", "", "")
	requestID := fs.String("request", "", "")
	socketPath := fs.String("socket", "", "")
	uses := fs.Int("uses", 1, "")
	uidStr := fs.String("uid", "", "")
	requireApproval := fs.Bool("require-approval", false, "")
	if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 {
		return fail("invalid exam-server arguments", 2), true
	}
	if *storeDir == "" {
		return fail("--store DIR is required", 2), true
	}
	switch sub {
	case "init":
		s, err := examserver.Init(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		return emit(plan.Object{"stage": "exam_server", "ready": true, "store": s.Dir, "fingerprint": s.Fingerprint}, "Initialized exam store "+s.Dir+"\nServer key fingerprint: "+s.Fingerprint, 0), true
	case "key":
		s, err := examserver.Open(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		return emit(plan.Object{"stage": "exam_server", "ready": true, "fingerprint": s.Fingerprint}, s.Fingerprint, 0), true
	case "pack":
		if *projectDir == "" {
			return fail("--project DIR is required", 2), true
		}
		s, err := examserver.Open(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		p, err := resolveOwnerPlan(*projectDir, given)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		meta, err := s.AddPack(context.Background(), p, version)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		return emit(plan.Object{"stage": "exam_server", "ready": true, "pack": meta.ID, "tasks": meta.Aliases, "scenario_hash": meta.ScenarioHash, "fingerprint": s.Fingerprint}, "Pack "+meta.ID, 0), true
	case "export-public":
		if *packID == "" || *outDir == "" || *backend == "" || *grantID == "" || *tokenFile == "" {
			return fail("--pack, --out, --backend, --grant and --token-file are required", 2), true
		}
		s, err := examserver.Open(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		meta, err := s.LoadPack(*packID)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		proj, _, err := staticProject(meta.ProjectRoot, given)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		err = s.ExportPublic(proj, examserver.ExportOptions{PackID: *packID, OutDir: *outDir, Backend: *backend, GrantID: *grantID, TokenFile: *tokenFile})
		if err != nil {
			return fail(err.Error(), 1), true
		}
		return emit(plan.Object{"stage": "exam_server", "ready": true, "out": *outDir, "pack": *packID}, "Exported public project to "+*outDir, 0), true
	case "grant":
		if *packID == "" {
			return fail("--pack ID is required", 2), true
		}
		s, err := examserver.Open(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		var allowed []int
		if *uidStr != "" {
			uid, err := strconv.Atoi(*uidStr)
			if err != nil || uid < 0 {
				return fail("invalid --uid", 2), true
			}
			allowed = []int{uid}
		}
		g, token, err := s.CreateGrant(examserver.GrantOptions{Pack: *packID, Uses: *uses, AllowedUIDs: allowed, RequireApproval: *requireApproval})
		if err != nil {
			return fail(err.Error(), 1), true
		}
		return emit(plan.Object{"stage": "exam_server", "ready": true, "grant": g.ID, "token": token, "pack": g.Pack, "uses": g.Uses, "require_approval": g.RequireApproval}, fmt.Sprintf("Grant: %s\nToken (shown once): %s", g.ID, token), 0), true
	case "approve":
		if *grantID == "" || *requestID == "" {
			return fail("--grant and --request are required", 2), true
		}
		s, err := examserver.Open(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		if err := s.ApproveRequest(*grantID, *requestID); err != nil {
			return fail(err.Error(), 1), true
		}
		return emit(plan.Object{"stage": "exam_server", "ready": true, "grant": *grantID, "request": *requestID}, "Approved "+*requestID, 0), true
	case "status":
		s, err := examserver.Open(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		info := plan.Object{"stage": "exam_server", "ready": true, "store": s.Dir, "fingerprint": s.Fingerprint}
		if *grantID != "" {
			g, err := s.LoadGrant(*grantID)
			if err != nil {
				return fail(err.Error(), 1), true
			}
			info["grant"] = g
		}
		return emit(info, "Exam store "+s.Dir+" ("+s.Fingerprint+")", 0), true
	case "serve":
		if *socketPath == "" {
			return fail("--socket PATH is required", 2), true
		}
		s, err := examserver.Open(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		srv := &examserver.Server{Store: s, Resolve: func(root string) (*plan.Plan, error) { return resolveOwnerPlan(root, given) }}
		if err := srv.ServeUnix(ctx, *socketPath); err != nil {
			return fail(err.Error(), 1), true
		}
		return 0, true
	case "stdio":
		s, err := examserver.Open(*storeDir)
		if err != nil {
			return fail(err.Error(), 1), true
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		srv := &examserver.Server{Store: s, Resolve: func(root string) (*plan.Plan, error) { return resolveOwnerPlan(root, given) }}
		if err := srv.ServeStdio(ctx); err != nil {
			return fail(err.Error(), 1), true
		}
		return 0, true
	default:
		return fail("unknown exam-server subcommand: "+sub, 2), true
	}
}

func resolveOwnerPlan(projectDir, given string) (*plan.Plan, error) {
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, err
	}
	p, method, err := staticProject(abs, given)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errors.New("owner project invalid")
	}
	return plan.ResolveDraft(p, method)
}
