package worker

import (
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
)

const rule = `{"type":"weighted-strings-v1","weights":{"queue":7,"priority":3}}`

func TestWeighted(t *testing.T) {
	w, err := ParseWeights([]byte(rule))
	must(t, err)
	label := []byte(`{"queue":"PAY","priority":"P1"}`)
	for _, tt := range []struct {
		answer string
		score  json.Number
	}{
		{string(label), "1"}, {`{"queue":"PAY","priority":"P2"}`, "0.7"},
		{`{"queue":"X","priority":"P1"}`, "0.3"}, {`{"queue":"PAY","priority":[]}`, "0.7"},
		{`{"queue":"PAY"}`, "0"}, {`{"queue":"PAY","priority":"P1","extra":0}`, "0"},
		{`{"queue":"PAY","priority":"P1","queue":"PAY"}`, "0"}, {`{"queue":"PAY","x":"P1"}`, "0"},
		{"", "0"}, {`not json`, "0"}, {`[]`, "0"},
	} {
		n, err := w.Score(label, []byte(tt.answer))
		if err != nil || n != tt.score {
			t.Fatal(tt, n, err)
		}
	}
	for _, malformed := range []string{"", `{}`, `{"queue":1,"priority":"P1"}`, `{"queue":"PAY","a":0}`} {
		if _, err = w.Score([]byte(malformed), nil); err == nil {
			t.Fatal(malformed)
		}
	}
	for _, bad := range []string{`{}`, `{"a":0}`, `{"a":-1}`, `{"a":1.2}`, `{"a":true}`, `{"a":1,"a":2}`, `{"a":1000000000,"b":1}`, `{" ":1}`} {
		if _, err = ParseWeights([]byte(`{"type":"weighted-strings-v1","weights":` + bad + `}`)); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestStandaloneWeighted(t *testing.T) {
	job := task{path: t.TempDir(), artifact: "result.json", python: "/no-interpreter"}
	product := t.TempDir()
	tests := filepath.Join(job.path, "tests")
	file(t, filepath.Join(tests, "grading/rule.json"), rule)
	file(t, filepath.Join(tests, "case/label"), `{"queue":"PAY","priority":"P1"}`)
	file(t, filepath.Join(tests, "grading.json"), `{"artifact":"result.json","command":["@weighted-strings-v1"]}`)
	n, err := job.score(product, io.Discard)
	must(t, err)
	if n != "0" {
		t.Fatal(n)
	}
	file(t, filepath.Join(product, "artifacts/work/result.json"), `{"queue":"PAY","priority":"P2"}`)
	n, err = job.score(product, io.Discard)
	must(t, err)
	if n != "0.7" {
		t.Fatal(n)
	}
}
