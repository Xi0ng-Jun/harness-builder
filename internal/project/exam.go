package project

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

var (
	fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	grantPattern       = regexp.MustCompile(`^g[0-9a-f]{16}$`)
	aliasPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

// validateExam keeps exam-only settings within the original bounds. With an
// exam backend, no reserved task may exist locally: the development side
// must never hold the holdout it will be judged on.
func (p *Project) validateExam() error {
	e := p.Exam
	if e.Repeats < 1 || e.Repeats > 1000 || e.Uses < 1 || e.Uses > 1000 {
		return errors.New("[exam] repeats and uses must be positive whole numbers")
	}
	if !p.RemoteExam() {
		if e.ServerKey != "" || e.Descriptor != "" || e.Grant != "" || e.TokenFile != "" {
			return errors.New("[exam] server_key, descriptor, grant and token_file need an exam backend")
		}
		return nil
	}
	if !strings.HasPrefix(e.Backend, "unix:/") && !strings.HasPrefix(e.Backend, "ssh:") {
		return errors.New("[exam] backend must be unix:/ABSOLUTE/SOCKET or ssh:USER@HOST")
	}
	if !fingerprintPattern.MatchString(e.ServerKey) || !grantPattern.MatchString(e.Grant) {
		return errors.New("[exam] needs the exam server key fingerprint and a grant ID from the exam owner")
	}
	if strings.TrimSpace(e.TokenFile) == "" || !filepath.IsLocal(e.Descriptor) {
		return errors.New("[exam] needs a token_file and a project-relative descriptor")
	}
	if len(p.Tasks.Exam) != 0 || p.Tasks.ExamDir != "" || p.Tasks.Table != nil && p.Tasks.Table.Reserved != "" {
		return errors.New("EXAM_EXPOSED: with an exam backend, reserved tasks must not be present in the development project")
	}
	tasks, err := readDescriptorTasks(filepath.Join(p.Root, e.Descriptor))
	if err != nil {
		return err
	}
	p.RemoteTasks = tasks
	return nil
}

// readDescriptorTasks reads only the published task aliases. The plan
// verifies the exam server's signature and binding before any approval.
func readDescriptorTasks(path string) ([]string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("[exam] descriptor unreadable; ask the exam owner to export it")
	}
	defer f.Close()
	var doc struct {
		Record struct {
			Tasks []string `json:"tasks"`
		} `json:"record"`
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, errors.New("[exam] descriptor must be a small regular file")
	}
	if err = json.NewDecoder(f).Decode(&doc); err != nil || len(doc.Record.Tasks) == 0 {
		return nil, errors.New("[exam] descriptor lists no reserved tasks")
	}
	seen := map[string]bool{}
	for _, id := range doc.Record.Tasks {
		if !aliasPattern.MatchString(id) || seen[id] {
			return nil, errors.New("[exam] descriptor has invalid task aliases")
		}
		seen[id] = true
	}
	return doc.Record.Tasks, nil
}

// ExamTasks are the reserved tasks the exam is held on, local or remote.
func (p *Project) ExamTasks() []string {
	if p.RemoteExam() {
		return p.RemoteTasks
	}
	return p.Tasks.Exam
}

// examBudget counts every exam object: the delivery, each comparison and the
// optional no-model control, over every reserved task and repeat. One
// invalid rerun per attempt is allowed, as in the fixed grading.
func (p *Project) examBudget() Object {
	objects := 2
	if p.Exam.WithoutModel {
		objects++
	}
	n := objects * len(p.ExamTasks()) * max(1, p.Exam.Repeats)
	return Object{"runs": n, "max_runs": 2 * n}
}
