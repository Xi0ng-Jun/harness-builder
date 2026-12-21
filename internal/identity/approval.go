package identity

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func readObject(path string) (map[string]any, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular approval record")
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	record, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	obj, ok := record.(map[string]any)
	if !ok {
		return nil, errors.New("expected an approval object")
	}
	return obj, nil
}

// Check recomputes the plan supplied by the host and the two identities in
// the snapshot. A resumed run must also match the previously recorded tree.
func Check(root string, inputs map[string]any, accepted, expected string) (string, error) {
	plan, err := Digest(inputs)
	if err != nil || plan != accepted || inputs == nil {
		return "", errors.New("PLAN_CHANGED: approved inputs or scope differ")
	}
	snapshot, err := Tree(root)
	if err != nil {
		return "", err
	}
	if expected != "" && snapshot != expected {
		return "", errors.New("Frozen snapshot changed; refusing to continue")
	}
	for _, name := range []string{"evaluation", "method"} {
		obj, err := readObject(filepath.Join(root, name+".json"))
		if err != nil {
			return "", err
		}
		field := name + "_id"
		if name == "method" {
			if id, ok := obj[field].(string); !ok || id != inputs[field] {
				return "", errors.New("frozen method ID differs")
			}
			delete(obj, field)
		}
		digest, err := Digest(obj)
		if err != nil || digest != inputs[field] {
			return "", fmt.Errorf("frozen %s differs from approved inputs", name)
		}
	}
	return snapshot, nil
}

func Verify(in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	value, err := Decode(raw)
	if err != nil {
		return err
	}
	req, _ := value.(map[string]any)
	root, _ := req["root"].(string)
	plan, _ := req["plan_id"].(string)
	inputs, _ := req["inputs"].(map[string]any)
	expected, ok := req["snapshot_hash"].(string)
	if !ok || !filepath.IsAbs(root) || len(plan) != 64 || len(req) != 4 {
		return errors.New("invalid approval request")
	}
	digest, err := Check(root, inputs, plan, expected)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, digest)
	return err
}
