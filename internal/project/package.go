package project

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"harness-builder/internal/identity"
	"harness-builder/internal/worker"
)

func (p *Project) packageOptions() error {
	a, g := p.Agent, p.Evaluation
	cmds := [][]string{g.Command}
	if p.FileProgram() {
		cmds = append([][]string{a.Command}, cmds...)
	}
	for _, cmd := range cmds {
		if len(cmd) == 0 || slices.ContainsFunc(cmd, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			return errors.New("command must be a nonempty array of arguments")
		}
	}
	if p.FileProgram() && !slices.ContainsFunc(a.Command[1:], func(arg string) bool { return strings.Contains(arg, "{harness}") }) {
		return errors.New("Include {harness} in agent.command where the program reads its configuration.")
	}
	if !strings.HasPrefix(filepath.Clean(g.Rule), "grading/") {
		return errors.New("SCORING_RULE_REQUIRED: provide the fixed rule in grading/.")
	}
	if len(g.Checks) == 0 {
		return errors.New("SAMPLES_REQUIRED: supply known reference and wrong submissions.")
	}
	for id, item := range g.Checks {
		sample, _ := item.(Object)
		if err := fields(sample, "", "reference wrong score wrong_score empty_score", ""); err != nil {
			return fmt.Errorf("SAMPLE_FIELD_REQUIRED: %s: %w", id, err)
		}
		if !higher(sample["score"], sample["wrong_score"]) || !higher(sample["score"], sample["empty_score"]) {
			return fmt.Errorf("SAMPLE_SCORES_INVALID: %s: reference must beat both wrong and empty", id)
		}
		for _, k := range []string{"reference", "wrong"} {
			path, _ := sample[k].(string)
			if !strings.HasPrefix(filepath.Clean(path), "private/") || slices.Contains(strings.Split(path, "/"), "..") {
				return errors.New("Keep known submissions in private/.")
			}
		}
		if filepath.Clean(sample["reference"].(string)) == filepath.Clean(sample["wrong"].(string)) {
			return errors.New("Supply different reference and wrong submissions.")
		}
	}
	return nil
}

func (p *Project) packageCommands() error {
	a, g := p.Agent, p.Evaluation
	if p.FileProgram() {
		entry, err := safePath(filepath.Join(p.Root, a.Runtime), a.Command[0], false, true)
		if err != nil || syscall.Access(entry, 1) != nil {
			return errors.New("The agent program must be executable inside its runtime.")
		}
	}
	rule, err := safePath(p.Root, g.Rule, false, false)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(rule)
	if err != nil || !utf8.Valid(raw) || strings.TrimSpace(string(raw)) == "" {
		return errors.New("Provide a nonempty UTF-8 rule in grading/.")
	}
	grader := g.Command[0]
	root := filepath.Join(p.Root, "grading")
	if grader == "python3" {
		if len(g.Command) < 2 || strings.HasPrefix(g.Command[1], "-") {
			return errors.New("Use an offline python3 script in grading/.")
		}
		if _, err = safePath(root, g.Command[1], false, false); err != nil {
			return err
		}
		p.Interpreter, err = worker.ProjectPython()
		return err
	}
	path, err := safePath(root, grader, false, false)
	if err != nil || grader != "./"+filepath.Clean(grader) || syscall.Access(path, 1) != nil {
		return errors.New("Use python3 SCRIPT or ./EXECUTABLE inside grading/.")
	}
	return nil
}

func packageDigest(instruction, input string) (string, error) {
	prompt, err := identity.File(instruction)
	if err != nil {
		return "", err
	}
	tree, err := identity.Tree(input)
	if err != nil {
		return "", err
	}
	return identity.Digest(Object{"prompt": prompt, "files": tree})
}

func (p *Project) packageCases(inputs string) error {
	if err := p.packageCommands(); err != nil {
		return err
	}
	t, g := p.Tasks, p.Evaluation
	if len(t.Practice) == 0 || len(t.Exam) == 0 && !p.trial() && !p.RemoteExam() {
		return errors.New("SPLIT_REQUIRED: reserve independent cases or select one public trial")
	}
	ids := map[string]bool{}
	groups, seen := map[string]string{}, map[string]string{}
	for _, split := range []struct {
		side string
		ids  []string
	}{{"practice", t.Practice}, {"exam", t.Exam}} {
		for _, id := range split.ids {
			if !identifier.MatchString(id) || ids[id] {
				return errors.New("duplicate or invalid task ID")
			}
			ids[id] = true
			group := t.Groups[id]
			if group == "" {
				group = id
			}
			if other := groups[group]; other != "" && other != split.side {
				return errors.New("related tasks must be on one side")
			}
			groups[group] = split.side
			dir := filepath.Join(inputs, id)
			instruction, err := safePath(dir, "instruction.md", false, true)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(instruction)
			text := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(raw))
			if err != nil || !utf8.Valid(raw) || strings.TrimSpace(text) == "" || seen[text] != "" && seen[text] != split.side {
				return fmt.Errorf("%s: empty or shared practice and exam instruction", id)
			}
			seen[text] = split.side
			input, err := safePath(dir, "input", true, true)
			if err != nil {
				return err
			}
			files, err := os.ReadDir(input)
			if err != nil {
				return err
			}
			for _, file := range files {
				if file.Name() == g.Artifact {
					return errors.New("The declared output must not exist in the public input.")
				}
				if slices.Contains([]string{"dockerfile", "docker-compose.yaml"}, strings.ToLower(file.Name())) {
					return errors.New("reserved Harbor build file in public inputs")
				}
			}
			if st, err := os.Lstat(filepath.Join(dir, "private")); err == nil && !st.IsDir() || err != nil && !errors.Is(err, os.ErrNotExist) {
				return errors.New("expected private case directory")
			}
			digest, err := packageDigest(instruction, input)
			if err != nil {
				return err
			}
			item := Case{ID: id, Side: split.side, Source: filepath.Join(t.Path, id), Digest: digest, Group: t.Groups[id], input: literal(text)}
			if sample, ok := g.Checks[id].(Object); ok {
				for _, key := range []string{"reference", "wrong"} {
					folder, err := safePath(p.Root, sample[key].(string), true, false)
					if err != nil {
						return err
					}
					if _, err = safePath(folder, g.Artifact, false, false); err != nil {
						return err
					}
				}
			}
			p.Cases = append(p.Cases, item)
		}
	}
	for id := range g.Checks {
		if !ids[id] {
			return errors.New("Unknown task in evaluation.checks")
		}
	}
	return p.validateGroups(ids)
}
