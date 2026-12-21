package portable

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/configfile"
)

// ResearchWorker runs one fixed read-only delegated developer assignment. It
// only reads the supplied assignment, fixed rules and read-only context, then
// publishes one plain-text answer to result.md in the worker directory.
func ResearchWorker() error {
	worker := os.Getenv("HB_WORKER")
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if worker == "" || filepath.Base(cwd) != worker {
		return errors.New("invalid research worker directory")
	}
	briefPath := os.Getenv("HB_BRIEF")
	rootBriefPath := os.Getenv("HB_ROOT_BRIEF")
	taskRoot := os.Getenv("HB_TASKS")
	materialRoot := os.Getenv("HB_MATERIALS")
	workspace := os.Getenv("HB_WORKSPACE")
	if briefPath == "" || rootBriefPath == "" || taskRoot == "" || materialRoot == "" || workspace == "" {
		return errors.New("missing research worker environment")
	}
	brief, err := textFile(briefPath)
	if err != nil {
		return err
	}
	rules, err := textFile(rootBriefPath)
	if err != nil {
		return err
	}
	tasks, err := texts(taskRoot)
	if err != nil {
		return err
	}
	materials, err := texts(materialRoot)
	if err != nil {
		return err
	}
	harness, err := texts(filepath.Join(workspace, "harness"))
	if err != nil {
		return err
	}
	context := object{"tasks": tasks, "materials": materials, "harness": harness}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(context); err != nil {
		return err
	}
	system := "You are a delegated developer. Follow the fixed rules and assignment below. Write your findings to result.md in the current directory.\n\nFixed rules:\n" +
		rules + "\n\nAssignment:\n" + brief
	answer, err := ask(system, strings.TrimSuffix(encoded.String(), "\n"))
	if err != nil {
		return err
	}
	return configfile.Create("result.md", []byte(answer))
}
