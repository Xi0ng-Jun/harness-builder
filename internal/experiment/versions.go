package experiment

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

var versionName = regexp.MustCompile(`^v(0|[1-9][0-9]*)$`)

func (s *Session) history(visit func(string, int, Object) error) error {
	_, err := ledger.Read(s.Log, func(e ledger.Record) error {
		decoded, err := identity.Decode(e.Data)
		if err != nil {
			return err
		}
		return visit(e.Kind, e.Seq, decoded.(Object))
	})
	return err
}

func (s *Session) versionPath(version string) string {
	return filepath.Join(s.State, "harness/versions", version)
}

func (s *Session) candidate(path string) (string, error) {
	if s.Plan != nil && s.Plan.IsBenchmark() {
		return s.benchmarkCandidate(path)
	}
	if s.Plan.Scenario != nil {
		return scenarioCandidate(path)
	}
	return candidateTree(path, s.Plan.EditableTree(), s.Plan.Project.Agent.Editable)
}

// A scenario harness is the whole folder: regular files and directories
// only, without links, devices or interpreter caches.
func scenarioCandidate(path string) (string, error) {
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return "", errors.New("invalid harness directory")
	}
	if err := validateCandidateFiles(os.DirFS(path)); err != nil {
		return "", err
	}
	return identity.Tree(path)
}

func validateCandidateFiles(tree fs.FS) error {
	return fs.WalkDir(tree, ".", func(file string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if file == "." {
			return nil
		}
		if e.Name() == "__pycache__" || e.Name() == ".git" {
			return errors.New("untracked metadata in candidate")
		}
		if e.IsDir() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errors.New("candidate may contain only regular files and directories")
		}
		return nil
	})
}

// A trailing slash authorizes a subtree. A file, or the parent of an
// explicitly listed file, must never grant access to its siblings.
func candidateTree(path string, expected map[string]bool, editable []string) (string, error) {
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return "", errors.New("invalid harness directory")
	}
	editableDirs := map[string]bool{}
	for _, name := range editable {
		if strings.HasSuffix(name, "/") {
			editableDirs[filepath.Clean(name)] = true
		}
	}
	inside := func(name string) bool {
		for parent := filepath.Dir(name); parent != "." && parent != "/"; parent = filepath.Dir(parent) {
			if editableDirs[parent] {
				return true
			}
		}
		return false
	}
	for name := range expected {
		if inside(name) {
			delete(expected, name)
		}
	}
	err := filepath.WalkDir(path, func(file string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if file == path {
			return nil
		}
		rel, err := filepath.Rel(path, file)
		if err != nil {
			return err
		}
		dir, ok := expected[rel]
		if !ok && !inside(rel) || ok && dir != e.IsDir() {
			return errors.New("unexpected path in portable candidate")
		}
		delete(expected, rel)
		if e.Name() == "__pycache__" || e.Name() == ".git" {
			return errors.New("untracked metadata in candidate")
		}
		if e.IsDir() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errors.New("unexpected path in portable candidate")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(expected) != 0 {
		return "", errors.New("incomplete editable tree")
	}
	return identity.Tree(path)
}

func (s *Session) saveCandidate(note string) (string, string, error) {
	src := filepath.Join(s.State, "workspace/harness")
	return s.saveTree(src, note)
}

func (s *Session) saveTree(src, note string) (string, string, error) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	hash, err := s.candidate(src)
	if err != nil {
		return "", "", err
	}
	existing := ""
	err = s.history(func(kind string, _ int, data Object) error {
		if kind == "harness_saved" && data["hash"] == hash {
			existing, _ = data["version"].(string)
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	if existing != "" {
		if !versionName.MatchString(existing) {
			return "", "", errors.New("invalid stored version")
		}
		if got, err := s.candidate(s.versionPath(existing)); err != nil || got != hash {
			return "", "", errors.New("saved version changed")
		}
		return existing, hash, nil
	}
	parent := s.versionPath("")
	tmp, err := os.MkdirTemp(parent, ".incoming-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(tmp)
	if err = os.CopyFS(tmp, os.DirFS(src)); err != nil {
		return "", "", err
	}
	if got, err := s.candidate(tmp); err != nil || got != hash {
		return "", "", errors.New("candidate changed while saving")
	}
	// The session owns the exclusive lock; don't reuse a number left by an interrupted save.
	var version, path string
	for n := 1; ; n++ {
		version = fmt.Sprintf("v%d", n)
		path = s.versionPath(version)
		_, err = os.Lstat(path)
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
		_, err = os.Lstat(path + ".json")
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return "", "", err
		}
	}
	if err = os.Rename(tmp, path); err != nil {
		return "", "", err
	}
	if err = seal(path); err != nil {
		return "", "", err
	}
	data := Object{"version": version, "hash": hash, "note": note, "created": time.Now().UTC().Format(stamp)}
	if err = store(path+".json", data); err != nil {
		return "", "", err
	}
	return version, hash, s.append(event{"harness_saved", data})
}

func (r *Runtime) deliveryCheckMode() string {
	if r.Plan != nil && r.Plan.Scenario != nil && r.Plan.Scenario.Developer["delivery_check"] == "static" {
		return "static"
	}
	return "trial"
}

func (r *Runtime) delivery(version string) (string, error) {
	return r.deliveryTask(version, "")
}

func (r *Runtime) deliveryTask(version, task string) (string, error) {
	if err := r.recheck(); err != nil {
		return "", err
	}
	if task == "" {
		task = r.Plan.Project.Tasks.Practice[0]
	} else if r.Plan.Session.Sides[task] != "practice" {
		return "", fmt.Errorf("task %q is not a practice task", task)
	}
	static := r.deliveryCheckMode() == "static"
	if !versionName.MatchString(version) {
		return "", errors.New("invalid nominated version")
	}
	var designation int
	var named, stored string
	err := r.history(func(kind string, seq int, d Object) error {
		switch kind {
		case "harness_saved":
			if d["version"] == version {
				stored, _ = d["hash"].(string)
			}
		case "delivery_designated":
			designation = seq
			named = ""
			if d["version"] == version {
				named, _ = d["hash"].(string)
			}
		case "exam_started":
			return errors.New("development is closed")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if named == "" || named != stored {
		return "", errors.New("delivery designation changed")
	}
	data := Object{"version": version, "hash": named, "designation": designation}
	if static {
		data["mode"] = "static"
	}
	path := r.versionPath(version)
	fail := func(message string) (string, error) {
		data["outcome"], data["problems"] = "failed", []string{message}
		data["task"], data["area"], data["run"] = nil, nil, nil
		return "failed", r.append(event{"delivery_checked", data})
	}
	if err := r.checkedChoice(version, named); err != nil {
		return fail(err.Error())
	}
	manifest := filepath.Join(path, "MANIFEST.md")
	data["manifest_sha256"], err = identity.File(manifest)
	if err != nil {
		return "", err
	}
	if err = r.begin(event{"delivery_frozen", data}); err != nil {
		return "", err
	}
	if static {
		data["outcome"], data["problems"] = "passed", []string{}
		data["task"], data["area"], data["run"] = nil, nil, nil
		return "passed", r.append(event{"delivery_checked", data})
	}
	tmp, err := os.MkdirTemp(r.State, ".trial-")
	if err != nil {
		return "", err
	}
	defer func() {
		filepath.WalkDir(tmp, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		})
		os.RemoveAll(tmp)
	}()
	if err = os.CopyFS(tmp, os.DirFS(path)); err != nil {
		return "", err
	}
	if err = seal(tmp); err != nil {
		return "", err
	}
	a := attempt{version: version, harness: tmp, hash: named, pool: "delivery", area: "dev/trial", task: task}
	outcome := "passed"
	a.completion = func(record Object) event {
		problems := []string{}
		if invalid := record["invalid"].(Object); invalid["verdict"] == "invalid" {
			outcome = "invalid"
			problems = append(problems, "the trial run met the invalid-run condition: "+fmt.Sprint(invalid["reason"]))
		} else {
			for _, op := range []string{"run", "score"} {
				result := record[op+"_result"].(Object)
				if result["timed_out"] == true {
					problems = append(problems, "the "+op+" command ran into its time limit")
				} else if result["exit_code"] != 0 {
					problems = append(problems, fmt.Sprintf("the %s command ended with exit code %v", op, result["exit_code"]))
				}
			}
			if len(problems) > 0 {
				outcome = "failed"
			}
		}
		data["outcome"], data["problems"], data["run"], data["area"], data["task"] = outcome, problems, record["run"], a.area, a.task
		return event{"delivery_checked", data}
	}
	_, err = r.run(r.ctx, a)
	return outcome, err
}
