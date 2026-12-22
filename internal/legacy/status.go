package legacy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/legacystate"
)

// Status summarizes the recorded state of a legacy directory.
func Status(s *legacystate.State) (Object, error) {
	recs, err := s.Entries()
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, r := range recs {
		counts[r.Kind]++
	}
	var lastNom, lastDel any
	if nom, err := s.Last("delivery_designated"); err == nil && nom != nil {
		lastNom = nom["version"]
	}
	if del, err := s.Last("delivery_checked"); err == nil && del != nil {
		lastDel = del
	}
	return Object{
		"state":       s.Root,
		"records":     len(recs),
		"counts":      counts,
		"nominated":   lastNom,
		"delivery":    lastDel,
		"stop_flag":   s.Stopped(),
		"isolation":   false,
		"exam_domain": "none",
	}, nil
}

// Results collects run_finished and delivery_checked records into a summary object.
func Results(s *legacystate.State) (Object, error) {
	recs, err := s.Entries()
	if err != nil {
		return nil, err
	}
	runs := []any{}
	versions := []any{}
	var delivery any
	for _, r := range recs {
		var obj Object
		_ = json.Unmarshal(r.Data, &obj)
		switch r.Kind {
		case "run_finished":
			runs = append(runs, obj)
		case "harness_saved":
			versions = append(versions, obj)
		case "delivery_checked":
			delivery = obj
		}
	}
	return Object{"state": s.Root, "versions": versions, "runs": runs, "delivery": delivery}, nil
}

// Report renders a concise plain-text report and writes report.txt in s.Root.
func Report(s *legacystate.State) (string, error) {
	st, err := Status(s)
	if err != nil {
		return "", err
	}
	res, err := Results(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Legacy state report: %s\n", s.Root)
	fmt.Fprintf(&b, "Records: %v\n", st["records"])
	fmt.Fprintf(&b, "Versions: %d\n", len(res["versions"].([]any)))
	fmt.Fprintf(&b, "Runs: %d\n", len(res["runs"].([]any)))
	if del, ok := res["delivery"].(Object); ok {
		fmt.Fprintf(&b, "Delivery: %v (%v, score=%v)\n", del["version"], del["outcome"], del["score"])
	} else {
		b.WriteString("Delivery: none\n")
	}
	text := b.String()
	_ = os.WriteFile(filepath.Join(s.Root, "report.txt"), []byte(text), 0o600)
	return text, nil
}

// Verify checks the ledger, materials, and harness versions.
func Verify(s *legacystate.State) (Object, error) {
	problems, err := s.Verify()
	return Object{"ok": err == nil && len(problems) == 0, "problems": problems}, err
}

// Export copies the delivery-accepted (or nominated) harness and a README.md into dest.
func Export(s *legacystate.State, dest string) (Object, error) {
	del, err := s.Last("delivery_checked")
	if err != nil {
		return nil, err
	}
	if del == nil || del["outcome"] != "passed" {
		return nil, errors.New("no delivery-accepted harness to export")
	}
	ver, _ := del["version"].(string)
	if ver == "" {
		return nil, errors.New("delivery record missing version")
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(absDest); err == nil {
		return nil, fmt.Errorf("destination %s already exists", absDest)
	}
	if err := copyDir(legacystate.VersionPath(s, ver), absDest); err != nil {
		return nil, err
	}
	readme := fmt.Sprintf("# Exported harness (%s)\n\nSource state: %s\nDelivery task: %v\nScore: %v\n", ver, s.Root, del["task"], del["score"])
	if err := os.WriteFile(filepath.Join(absDest, "README.md"), []byte(readme), 0o644); err != nil {
		return nil, err
	}
	return Object{"version": ver, "dest": absDest}, nil
}

// Stop requests a graceful stop of any running session in s.
func Stop(s *legacystate.State) (Object, error) {
	if err := s.RequestStop(); err != nil {
		return nil, err
	}
	return Object{"state": s.Root, "stop_requested": true}, nil
}

func stringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func copyDir(src, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		sp := filepath.Join(src, e.Name())
		dp := filepath.Join(dest, e.Name())
		if e.IsDir() {
			if err := copyDir(sp, dp); err != nil {
				return err
			}
			continue
		}
		info, err := os.Lstat(sp)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported entry %s", sp)
		}
		in, err := os.Open(sp)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()&0o755)
		if err != nil {
			in.Close()
			return err
		}
		_, err = io.Copy(out, in)
		in.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}
