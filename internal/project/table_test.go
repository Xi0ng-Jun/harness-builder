package project

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func tableSpec() Table {
	return Table{Input: "input", Label: "label", ID: "id", Split: "split", Practice: "dev", Exam: "test", PerCase: true}
}

func TestTableProjection(t *testing.T) {
	root, draft := prepared(t)
	spec := tableSpec()
	spec.Reserved = "sealed.jsonl"
	const public = `{"id":"样例 1","input":{"z":"<甲>","b":[1e0,true,null,9007199254740993]},"label":{"x":"a"},"extra":"never copy this"}`
	const hidden = `{"id":9007199254740993,"input":"withheld","label":{"x":"b"}}`
	put(t, root, "source.jsonl", "\ufeff"+public+"\n")
	put(t, root, spec.Reserved, hidden)
	id, _ := caseID("样例 1")
	draft["tasks"] = Object{"path": "source.jsonl", "table": spec, "practice": []string{id}, "exam": []string{"9007199254740993"}}
	if _, fallback, err := ConnectUntil(t.Context(), root, "", bytes.NewReader(encode(t, draft)), true, 0); err != nil || fallback != nil {
		t.Fatal(err)
	}
	p, err := Load(root, "")
	if err != nil || p == nil {
		t.Fatal(err)
	}
	l, err := p.Layout()
	if err != nil {
		t.Fatal(err)
	}
	dest, err := l.Stage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"tasks/" + id + "/environment/input.txt":                        `{"z": "<甲>", "b": [1.0, true, null, 9007199254740993]}`,
		"tasks/" + id + "/tests/case/label":                             `{"x": "a"}`,
		"private/9007199254740993/reference/artifacts/work/result.json": `{"x": "b"}`,
	} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q, %v", name, got, err)
		}
	}
	candidate, _, err := p.SelectTrial(id)
	if err != nil || candidate["source"] != "source.jsonl#"+id || candidate["group"] != nil {
		t.Fatal(candidate, err)
	}
	candidate["time"], candidate["plan_id"] = "now", "test"
	put(t, root, ".hb/exposures.jsonl", string(encode(t, candidate))+"\n")
	put(t, root, spec.Reserved, strings.Replace(hidden, "withheld", "modified", 1))
	if _, err = Load(root, ""); err != nil {
		t.Fatal(err)
	}
	put(t, root, spec.Reserved, strings.Replace(hidden, "9007199254740993", "2", 1))
	if _, err = Load(root, ""); err == nil || !strings.Contains(err.Error(), "SPLIT_REQUIRED") {
		t.Fatal(err)
	}
	put(t, root, spec.Reserved, hidden)
	candidate["source"] = "source.jsonl#9007199254740993"
	put(t, root, ".hb/exposures.jsonl", string(encode(t, candidate))+"\n")
	if _, err = Load(root, ""); err == nil || !strings.Contains(err.Error(), "EXAM_EXPOSED") {
		t.Fatal(err)
	}
}

func TestTableCSV(t *testing.T) {
	root := t.TempDir()
	const header = "id,split,input,label\r\n"
	put(t, root, "data.CSV", "\ufeff"+header+"\r\np,dev,\"hello,\r\nworld\nnext\",\"a\r\nb\"\r\nq,test,hidden,beta\r\n")
	p, err := tableSpec().read(root, "data.CSV", false)
	if err != nil || !slices.Equal(p.practice, []string{"p"}) || !slices.Equal(p.exam, []string{"q"}) || p.rows["p"].input != "hello,\r\nworld\nnext" || p.rows["p"].label != "a\r\nb" {
		t.Fatal(p, err)
	}
	put(t, root, "trial.csv", header+"p,dev,one,blue\n")
	p, err = tableSpec().read(root, "trial.csv", false)
	if err != nil || len(p.exam) != 0 || len(p.practice) != 1 {
		t.Fatal(p, err)
	}
	for _, bad := range []string{
		header + "a,dev,x,y\nb,dev,z,y\n", header + "a,dev,x,y\nb,unknown,z,y\n", header + "a,dev,x,y\na,test,z,y\n",
		header + "a,dev,x,\n", header + "a,dev,\xff,y\n", header + "a,dev,x,y,z\n", header + "a,dev,\"x,y\n", "id,split,input,label,id\na,dev,x,y,b\n",
	} {
		put(t, root, "bad.csv", bad)
		if _, err = tableSpec().read(root, "bad.csv", false); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestTableRejectsAmbiguousRows(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{
		`{"id":true,"split":"dev","input":"x","label":"y"}`,
		`{"id":2.5,"split":"dev","input":"x","label":"y"}`,
		`{"id":1,"split":"dev","input":null,"label":"y"}`,
		`{"id":1,"split":"dev","input":"x","input":"z","label":"y"}`,
		`{"id":1,"split":"dev","input":"x","label":{"x":1,"x":2}}`,
		`{"id":1,"split":"dev","input":"x","label":1e9999}`, `[1]`, "\n",
	} {
		put(t, root, "bad.jsonl", bad)
		if _, err := tableSpec().read(root, "bad.jsonl", false); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
