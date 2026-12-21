package qualification

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/identity"
)

func save(t *testing.T, path string, obj object) {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReadEvidence(t *testing.T) {
	root := t.TempDir()
	sample := object{"score": json.Number("1.0"), "wrong_score": json.Number("1e-07"), "empty_score": json.Number("0"), "wrong": "digest"}
	req := Request{Root: root, Order: []string{"p"}, Tasks: []string{"p", "e"}, Sides: map[string]string{"p": "practice", "e": "exam"}, Verifiers: map[string]string{"p": "v", "e": "v"}, Binding: object{"evaluation": "ev", "checks": object{"p": sample}}}
	check := func(reason string) Result {
		t.Helper()
		result := req.Read()
		if result.Reason != reason {
			t.Fatalf("want %s, got %+v", reason, result)
		}
		return result
	}
	check("VALIDATION_REQUIRED")
	key, err := identity.Digest(req.Binding)
	if err != nil {
		t.Fatal(err)
	}
	pointer := filepath.Join(root, key+".json")
	dest := filepath.Join(root, "validation-test")
	if err = os.MkdirAll(filepath.Join(dest, "p", "replay"), 0700); err != nil {
		t.Fatal(err)
	}
	save(t, pointer, object{"directory": filepath.Base(dest), "complete": false})
	pending := check("VALIDATION_INCOMPLETE")
	if pending.Report["last_step"] != "replay" || pending.Report["reported"] != 0 {
		t.Fatal(pending)
	}
	raw := object{"reference": json.Number("1.0"), "replay": json.Number("1"), "nop": json.Number("0"), "wrong": json.Number("1e-7"), "product": "ok", "passed": true}
	file := filepath.Join(dest, "p", "result.json")
	save(t, file, raw)
	row := object{"reference": json.Number("1.0"), "replay": json.Number("1"), "nop": json.Number("0"), "wrong": json.Number("1e-07"), "product": "ok", "passed": true, "id": "p", "side": "practice", "problems": []any{}, "expected": object{"reference": sample["score"], "wrong": sample["wrong_score"], "nop": sample["empty_score"]}}
	summary := object{"evaluation_id": "ev", "identity": key, "tasks": []any{row}}
	digest, err := identity.Digest(summary)
	if err != nil {
		t.Fatal(err)
	}
	save(t, filepath.Join(dest, "summary.json"), summary)
	save(t, pointer, object{"directory": filepath.Base(dest), "complete": true, "digest": digest})
	check("")
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out := new(bytes.Buffer)
	if err = Control(bytes.NewReader(data), out); err != nil || !bytes.Contains(out.Bytes(), []byte(`"covered":["p"]`)) {
		t.Fatal(out, err)
	}
	req.Verifiers["e"] = "other"
	check("VALIDATION_COVERAGE")
	req.Verifiers["e"] = "v"
	req.Sides["p"] = "exam"
	check("VALIDATION_DAMAGED")
	req.Sides["p"] = "practice"
	raw["wrong"] = true
	save(t, file, raw)
	check("VALIDATION_DAMAGED")
	if err = os.Rename(file, file+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(file+".old", file); err != nil {
		t.Fatal(err)
	}
	check("VALIDATION_DAMAGED")
	save(t, pointer, object{"directory": "validation-test/../other", "complete": false})
	check("VALIDATION_DAMAGED")
}

func TestAssess(t *testing.T) {
	for _, test := range []struct {
		step  string
		value any
	}{
		{"reference", true}, {"reference", json.Number("9007199254740993")}, {"wrong", json.Number("9007199254740992")}, {"nop", nil}, {"replay", json.Number("9007199254740993")}, {"product", "unverified"},
	} {
		ref := json.Number("9007199254740992.0")
		row := object{"passed": true, "reference": ref, "nop": json.Number("-1"), "replay": ref, "wrong": json.Number("0"), "product": "ok"}
		row[test.step] = test.value
		assess(row, object{"score": ref, "wrong": "required"}, "result.json")
		if row["passed"] != false || row["step"] != test.step {
			t.Fatal(row)
		}
	}
}
