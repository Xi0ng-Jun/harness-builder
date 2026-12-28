package benchmark

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/identity"
)

// tempDir returns a test directory that is made writable again before the
// testing package removes it, because packs and submissions are sealed.
func tempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Cleanup(func() { makeWritable(d) })
	return d
}

func makeWritable(root string) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink == 0 {
			info, ierr := d.Info()
			if ierr == nil {
				os.Chmod(path, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

const reservedID = "reserved-task-alpha"
const reservedSecret = "SECRET_ALPHA_ANSWER"

// fixtureAdapterToml is a generic file-answer adapter: score reads the
// submitted answer.txt and compares it with the private expected answer.
const fixtureAdapterToml = `schema = 1
id = "fixture-adapter"
revision = "r1"
source = "custom"
capabilities = ["workspace", "offline"]
[submission]
kind = "tree"
paths = ["answer.txt"]
max_bytes = 4096
max_files = 10
[score]
direction = "higher"
min = 0
max = 1
failure = 0
pass_at = 1
[commands]
score = ["./score"]
oracle = ["./official"]
`

// scorer: compares submission/answer.txt with private/expected.txt. The
// execution record lets conformance compare effective cwd and services.
const fixtureScore = `#!/bin/sh
req=$(cat)
field() { printf '%s' "$req" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }
sub=$(field submission); priv=$(field private); out=$(field output)
score=0
if [ -f "$sub/answer.txt" ] && cmp -s "$sub/answer.txt" "$priv/expected.txt"; then score=1; fi
echo "ok" > "$out/result.txt"
printf '{"schema":1,"status":"scored","score":%s,"metrics":{"passed":%s},"evidence":["result.txt"],"execution":{"cwd":"%s","services":[{"name":"build","argv":["make"],"exit_code":0},{"name":"test","argv":["make","test"],"exit_code":0}]}}' "$score" "$score" "$sub"
`

func fixtureAdapter(t *testing.T, dir string) string {
	t.Helper()
	writeFile(t, filepath.Join(dir, "adapter.toml"), fixtureAdapterToml, 0o644)
	writeFile(t, filepath.Join(dir, "score"), fixtureScore, 0o755)
	writeFile(t, filepath.Join(dir, "official"), fixtureScore, 0o755)
	return dir
}

const fixtureCatalog = `{"schema":1,"dataset_id":"fixture-set","revision":"v1",
"environments":{"env-a":{"profile":"plain"}},
"tasks":[
{"id":"t1","split":"practice","group":"g1","public":{"instruction":"tasks/t1/instruction.md","workspace":"tasks/t1/workspace"},"private":"private/t1","environment":"env-a",
 "checks":{"reference":"checks/t1/reference","wrong":"checks/t1/wrong","expected":{"reference":1,"wrong":0}}},
{"id":"t2","split":"practice","group":"g2","public":{"instruction":"tasks/t2/instruction.md","workspace":"tasks/t2/workspace"},"private":"private/t2","environment":"env-a",
 "checks":{"reference":"checks/t2/reference","wrong":"checks/t2/wrong"}},
{"id":"` + reservedID + `","split":"reserved","group":"reserved-group-zeta","source_id":"src-hidden-omega","public":{"instruction":"tasks/hidden-alpha/instruction.md","workspace":"tasks/hidden-alpha/workspace"},"private":"private/hidden-alpha","environment":"env-a"}
]}`

func fixtureSource(t *testing.T, dir string) string {
	t.Helper()
	writeFile(t, filepath.Join(dir, "catalog.json"), fixtureCatalog, 0o644)
	for _, id := range []string{"t1", "t2", "hidden-alpha"} {
		writeFile(t, filepath.Join(dir, "tasks", id, "instruction.md"), "Write the answer for "+id+"\n", 0o644)
		writeFile(t, filepath.Join(dir, "tasks", id, "workspace", "README"), "workspace "+id+"\n", 0o644)
	}
	writeFile(t, filepath.Join(dir, "private", "t1", "expected.txt"), "42\n", 0o644)
	writeFile(t, filepath.Join(dir, "private", "t2", "expected.txt"), "7\n", 0o644)
	writeFile(t, filepath.Join(dir, "private", "hidden-alpha", "expected.txt"), reservedSecret+"\n", 0o644)
	writeFile(t, filepath.Join(dir, "checks", "t1", "reference", "README"), "workspace t1\n", 0o644)
	writeFile(t, filepath.Join(dir, "checks", "t1", "reference", "answer.txt"), "42\n", 0o644)
	writeFile(t, filepath.Join(dir, "checks", "t1", "wrong", "README"), "workspace t1\n", 0o644)
	writeFile(t, filepath.Join(dir, "checks", "t1", "wrong", "answer.txt"), "41\n", 0o644)
	writeFile(t, filepath.Join(dir, "checks", "t2", "reference", "answer.txt"), "7\n", 0o644)
	writeFile(t, filepath.Join(dir, "checks", "t2", "wrong", "answer.txt"), "8\n", 0o644)
	return dir
}

type fixture struct{ adapter, source string }

func newFixture(t *testing.T) fixture {
	root := tempDir(t)
	return fixture{
		adapter: fixtureAdapter(t, filepath.Join(root, "adapter")),
		source:  fixtureSource(t, filepath.Join(root, "source")),
	}
}

func preparePack(t *testing.T, f fixture) *Pack {
	t.Helper()
	p, err := Prepare(context.Background(), f.adapter, f.source, filepath.Join(tempDir(t), "pack"), PrepareOptions{})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return p
}

func copyFixture(t *testing.T, f fixture) fixture {
	t.Helper()
	root := tempDir(t)
	g := fixture{adapter: filepath.Join(root, "adapter"), source: filepath.Join(root, "source")}
	for src, dst := range map[string]string{f.adapter: g.adapter, f.source: g.source} {
		if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
			t.Fatal(err)
		}
	}
	return g
}

func flipByte(t *testing.T, path, old, repl string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(old)) {
		t.Fatalf("%s lacks %q", path, old)
	}
	info, _ := os.Stat(path)
	os.Chmod(path, 0o644)
	writeFile(t, path, strings.Replace(string(raw), old, repl, 1), info.Mode().Perm())
}

func TestPackIdentity(t *testing.T) {
	f := newFixture(t)
	p := preparePack(t, f)
	if len(p.Lock.PackID) != 64 || len(p.Lock.PublicPackID) != 64 || p.Lock.PackID == p.Lock.PublicPackID {
		t.Fatalf("bad ids: %+v", p.Lock)
	}
	if p.Lock.Scope != ScopeLocal || p.Lock.Reserved.Count != 1 || p.Lock.AdapterDigest == "" || p.Lock.CatalogDigest == "" {
		t.Fatalf("unexpected lock: %+v", p.Lock)
	}
	if got := p.Lock.Split["reserved"]; len(got) != 1 || got[0] != reservedID {
		t.Fatalf("full lock must index reserved split: %v", p.Lock.Split)
	}
	for _, task := range p.Lock.Tasks {
		if len(task.Workspace) != 64 {
			t.Fatalf("missing baseline digest for %s", task.ID)
		}
	}
	// Sealed: no write bits anywhere.
	filepath.WalkDir(p.Root, func(path string, d fs.DirEntry, err error) error {
		info, _ := d.Info()
		if info.Mode().Perm()&0o222 != 0 {
			t.Errorf("%s is writable", path)
		}
		return nil
	})
	if _, err := Prepare(context.Background(), f.adapter, f.source, p.Root, PrepareOptions{}); err == nil {
		t.Fatal("Prepare must refuse an existing destination")
	}

	t.Run("move preserves ids", func(t *testing.T) {
		moved := filepath.Join(filepath.Dir(p.Root), "moved-pack")
		if err := os.Rename(p.Root, moved); err != nil {
			t.Fatal(err)
		}
		defer os.Rename(moved, p.Root)
		q, err := LoadPack(moved)
		if err != nil {
			t.Fatal(err)
		}
		if q.Lock.PackID != p.Lock.PackID || q.Lock.PublicPackID != p.Lock.PublicPackID {
			t.Fatal("ids changed after move")
		}
		// A fresh prepare of identical inputs elsewhere yields the same ids.
		r := preparePack(t, f)
		if r.Lock.PackID != p.Lock.PackID || r.Lock.PublicPackID != p.Lock.PublicPackID {
			t.Fatal("ids depend on location")
		}
	})

	t.Run("one byte changes invalidate", func(t *testing.T) {
		cases := map[string]func(g fixture){
			"adapter script": func(g fixture) { flipByte(t, filepath.Join(g.adapter, "score"), "score=0", "score=00") },
			"rule":           func(g fixture) { flipByte(t, filepath.Join(g.adapter, "adapter.toml"), "pass_at = 1", "pass_at = 0") },
			"limit": func(g fixture) {
				flipByte(t, filepath.Join(g.adapter, "adapter.toml"), "max_files = 10", "max_files = 11")
			},
			"catalog group": func(g fixture) { flipByte(t, filepath.Join(g.source, "catalog.json"), `"group":"g2"`, `"group":"g3"`) },
			"task file": func(g fixture) {
				flipByte(t, filepath.Join(g.source, "tasks", "t2", "workspace", "README"), "t2", "t3")
			},
			"private file": func(g fixture) { flipByte(t, filepath.Join(g.source, "private", "t1", "expected.txt"), "42", "43") },
		}
		for name, mutate := range cases {
			g := copyFixture(t, f)
			mutate(g)
			q := preparePack(t, g)
			if q.Lock.PackID == p.Lock.PackID {
				t.Errorf("%s: pack_id unchanged", name)
			}
		}
		// Reserved changes alter the public commitment without exposing it.
		g := copyFixture(t, f)
		flipByte(t, filepath.Join(g.source, "private", "hidden-alpha", "expected.txt"), "ALPHA", "ALPHB")
		if q := preparePack(t, g); q.Lock.PublicPackID == p.Lock.PublicPackID {
			t.Error("reserved private change must alter public_pack_id")
		}
		// Tampering with a sealed pack is detected on load.
		g = copyFixture(t, f)
		q := preparePack(t, g)
		target := filepath.Join(q.Root, "data", "tasks", "t1", "instruction.md")
		os.Chmod(filepath.Dir(target), 0o755)
		flipByte(t, target, "t1", "t9")
		if _, err := LoadPack(q.Root); err == nil {
			t.Error("LoadPack accepted a tampered pack")
		}
	})

	t.Run("public export", func(t *testing.T) {
		pub, err := ExportPublic(p, filepath.Join(tempDir(t), "public"))
		if err != nil {
			t.Fatal(err)
		}
		if pub.Lock.PublicPackID != p.Lock.PublicPackID {
			t.Fatalf("public id differs: %s vs %s", pub.Lock.PublicPackID, p.Lock.PublicPackID)
		}
		if pub.Lock.PackID == p.Lock.PackID || pub.Lock.Scope != ScopePublic || pub.Lock.Reserved.Count != 1 {
			t.Fatalf("unexpected public lock %+v", pub.Lock)
		}
		if again, err := LoadPack(pub.Root); err != nil || again.Lock.PublicPackID != p.Lock.PublicPackID {
			t.Fatalf("reload public: %v", err)
		}
		secretSum := fmt.Sprintf("%x", sha256.Sum256([]byte(reservedSecret+"\n")))
		privTree, _ := identity.Tree(filepath.Join(p.Root, "data", "private", "hidden-alpha"))
		forbidden := []string{reservedID, "src-hidden-omega", "hidden-alpha", "reserved-group-zeta", reservedSecret, secretSum, privTree}
		filepath.WalkDir(pub.Root, func(path string, d fs.DirEntry, err error) error {
			for _, bad := range forbidden {
				if strings.Contains(path, bad) {
					t.Errorf("public path %s leaks %q", path, bad)
				}
			}
			if d.Type().IsRegular() {
				raw, _ := os.ReadFile(path)
				for _, bad := range forbidden {
					if bytes.Contains(raw, []byte(bad)) {
						t.Errorf("public file %s leaks %q", path, bad)
					}
				}
			}
			return nil
		})
	})

	t.Run("replay derivation", func(t *testing.T) {
		before, err := identity.Tree(p.Root)
		if err != nil {
			t.Fatal(err)
		}
		r, err := DeriveReplayPack(p, filepath.Join(tempDir(t), "replay"), ReplayOptions{Tasks: []string{reservedID}, Purpose: "audit"})
		if err != nil {
			t.Fatal(err)
		}
		if r.Lock.Scope != ScopeReplay || r.Lock.Blind || !r.Lock.PreviouslyUsed || len(r.Lock.Provenance) != 1 ||
			r.Lock.Provenance[0].PackID != p.Lock.PackID || r.Lock.PackID == p.Lock.PackID {
			t.Fatalf("bad replay lock %+v", r.Lock)
		}
		if _, ok := r.Task(reservedID); !ok {
			t.Fatal("replay pack lacks released task")
		}
		if _, ok := r.Task("t1"); ok {
			t.Fatal("replay pack contains unselected task")
		}
		after, _ := identity.Tree(p.Root)
		q, err := LoadPack(p.Root)
		if err != nil || after != before || q.Lock.PackID != p.Lock.PackID || len(q.Lock.Split["reserved"]) != 1 {
			t.Fatalf("source pack mutated: %v", err)
		}
		if _, err := LoadPack(r.Root); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCatalogValidation(t *testing.T) {
	f := newFixture(t)
	cases := map[string][2]string{
		"duplicate id":        {`"id":"t2"`, `"id":"t1"`},
		"undeclared env":      {`"environment":"env-a"}`, `"environment":"env-b"}`},
		"missing file":        {`tasks/t2/instruction.md`, `tasks/t2/missing.md`},
		"bad split":           {`"split":"practice","group":"g2"`, `"split":"exam","group":"g2"`},
		"path escape":         {`"private":"private/t2"`, `"private":"../outside"`},
		"unknown key":         {`"dataset_id"`, `"extra":1,"dataset_id"`},
		"duplicate json key":  {`"revision":"v1"`, `"revision":"v1","revision":"v2"`},
		"cross split source":  {`"group":"g2",`, `"group":"g2","source_id":"src-hidden-omega",`},
		"private in public":   {`"private":"private/t2"`, `"private":"tasks/t1/workspace"`},
		"unused env":          {`"env-a":{"profile":"plain"}`, `"env-a":{"profile":"plain"},"env-z":{}`},
		"reference in public": {`"reference":"checks/t2/reference"`, `"reference":"tasks/t2/workspace"`},
		"same content across splits": {`"instruction":"tasks/hidden-alpha/instruction.md","workspace":"tasks/hidden-alpha/workspace"`,
			`"instruction":"tasks/t2/instruction.md","workspace":"tasks/t2/workspace"`},
	}
	for name, c := range cases {
		g := copyFixture(t, f)
		flipByte(t, filepath.Join(g.source, "catalog.json"), c[0], c[1])
		if _, err := Prepare(context.Background(), g.adapter, g.source, filepath.Join(tempDir(t), "p"), PrepareOptions{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Overlapping groups are reported, and rejected only when required.
	g := copyFixture(t, f)
	flipByte(t, filepath.Join(g.source, "catalog.json"), `"group":"reserved-group-zeta"`, `"group":"g1"`)
	p, err := Prepare(context.Background(), g.adapter, g.source, filepath.Join(tempDir(t), "p"), PrepareOptions{})
	if err != nil || len(p.Lock.GroupOverlap) != 1 || p.Lock.GroupOverlap[0] != "g1" {
		t.Fatalf("overlap not reported: %v %+v", err, p)
	}
	if _, err := Prepare(context.Background(), g.adapter, g.source, filepath.Join(tempDir(t), "p"), PrepareOptions{RequireDisjointGroups: true}); err == nil {
		t.Fatal("require_disjoint_groups ignored")
	}
}

func TestManifestStrict(t *testing.T) {
	if m, err := ParseManifest([]byte(fixtureAdapterToml)); err != nil || m.Submission.Kind != "tree" || m.Score.PassAt == nil || *m.Score.PassAt != 1 {
		t.Fatalf("parse: %v %+v", err, m)
	}
	bad := map[string][2]string{
		"unknown key":     {`revision = "r1"`, "revision = \"r1\"\nextra = 1"},
		"bad source":      {`source = "custom"`, `source = "paper"`},
		"bad kind":        {`kind = "tree"`, `kind = "zip"`},
		"bad direction":   {`direction = "higher"`, `direction = "up"`},
		"min over max":    {`min = 0`, `min = 2`},
		"failure range":   {`failure = 0`, `failure = 5`},
		"schema":          {`schema = 1`, `schema = 2`},
		"missing id":      {`id = "fixture-adapter"`, ``},
		"empty argv":      {`score = ["./score"]`, `score = []`},
		"absolute argv":   {`score = ["./score"]`, `score = ["/bin/sh"]`},
		"escaping argv":   {`score = ["./score"]`, `score = ["../score"]`},
		"escaping paths":  {`paths = ["answer.txt"]`, `paths = ["../answer.txt"]`},
		"symlink policy":  {`max_files = 10`, "max_files = 10\nsymlink_policy = \"follow\""},
		"unknown table":   {`[commands]`, "[extra]\nx = 1\n[commands]"},
		"free regex":      {`[commands]`, "[conformance]\nnormalize = [\"^.*$\"]\n[commands]"},
		"root temp":       {`[commands]`, "[conformance]\ntemp_prefixes = [\"/tmp\"]\n[commands]"},
		"short name":      {`[commands]`, "[conformance]\ncontainer_prefixes = [\"a\"]\n[commands]"},
		"whole component": {`[commands]`, "[conformance]\ntemp_prefixes = [\"/opt/grader/\"]\n[commands]"},
		"no stem":         {`[commands]`, "[conformance]\ntemp_prefixes = [\"/tmp/judge\"]\n[commands]"},
		"word container":  {`[commands]`, "[conformance]\ncontainer_prefixes = [\"build\"]\n[commands]"},
	}
	for name, c := range bad {
		raw := strings.Replace(fixtureAdapterToml, c[0], c[1], 1)
		if _, err := ParseManifest([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPrepareDynamic(t *testing.T) {
	f := newFixture(t)
	g := copyFixture(t, f)
	flipByte(t, filepath.Join(g.adapter, "adapter.toml"), "[commands]", "[commands]\nprepare = [\"./prepare\"]")
	// The converter copies the static source tree into dest.
	writeFile(t, filepath.Join(g.adapter, "prepare"), `#!/bin/sh
req=$(cat)
field() { printf '%s' "$req" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }
cp -R "$(field source)/." "$(field dest)/"
printf '{"schema":1,"catalog":"catalog.json"}'
`, 0o755)
	if _, err := Prepare(context.Background(), g.adapter, g.source, filepath.Join(tempDir(t), "p"), PrepareOptions{}); err == nil {
		t.Fatal("dynamic prepare ran without explicit trust")
	}
	p, err := Prepare(context.Background(), g.adapter, g.source, filepath.Join(tempDir(t), "p"), PrepareOptions{AllowDynamic: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Lock.Tasks) != 3 {
		t.Fatalf("tasks: %d", len(p.Lock.Tasks))
	}
	// Hard links in converter output are refused before sealing.
	writeFile(t, filepath.Join(g.adapter, "prepare"), `#!/bin/sh
req=$(cat)
field() { printf '%s' "$req" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }
cp -R "$(field source)/." "$(field dest)/"
ln "$(field dest)/catalog.json" "$(field dest)/linked.json"
printf '{"schema":1,"catalog":"catalog.json"}'
`, 0o755)
	if _, err := Prepare(context.Background(), g.adapter, g.source, filepath.Join(tempDir(t), "p"), PrepareOptions{AllowDynamic: true}); err == nil {
		t.Fatal("hard-linked converter output accepted")
	}
	// A failing converter is an infrastructure error and leaves no destination.
	writeFile(t, filepath.Join(g.adapter, "prepare"), "#!/bin/sh\necho broken >&2\nexit 3\n", 0o755)
	dest := filepath.Join(tempDir(t), "p")
	_, err = Prepare(context.Background(), g.adapter, g.source, dest, PrepareOptions{AllowDynamic: true})
	var infra *InfraError
	if !asInfra(err, &infra) || infra.InfraOK() {
		t.Fatalf("want InfraError, got %v", err)
	}
	if _, serr := os.Stat(dest); !os.IsNotExist(serr) {
		t.Fatal("failed prepare left a destination")
	}
}

func TestProtocolValidation(t *testing.T) {
	m, err := ParseManifest([]byte(fixtureAdapterToml))
	if err != nil {
		t.Fatal(err)
	}
	proto := `schedule = "paired"
seed = 41
repeats = 3
parallel_runs = 4
max_start_skew_ms = 5000
stop_skew_ms = 30000
max_skew_breaches_per_pool = 10
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`
	p, err := ParseComparisonProtocol([]byte(proto))
	if err != nil || p.Repeats != 3 || p.Seed != 41 {
		t.Fatalf("parse: %v %+v", err, p)
	}
	if err := p.ValidateFor(m); err != nil {
		t.Fatal(err)
	}
	noPass := *m
	noPass.Score.PassAt = nil
	if err := p.ValidateFor(&noPass); err == nil {
		t.Fatal("first_attempt_success without pass_at accepted")
	}
	for name, c := range map[string][2]string{
		"schedule": {`"paired"`, `"random"`}, "metric": {`"first_attempt_success"`, `"best"`},
		"repeats": {`repeats = 3`, `repeats = 0`}, "missing": {"seed = 41\n", ""},
		"unknown": {"seed = 41", "seed = 41\nfoo = 1"}, "skew order": {`stop_skew_ms = 30000`, `stop_skew_ms = 10`},
	} {
		if _, err := ParseComparisonProtocol([]byte(strings.Replace(proto, c[0], c[1], 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	dir := tempDir(t)
	spec := `split = "practice"
[[arms]]
id = "stock"
product = "solver-a"
harness = "versions/stock"
[[arms]]
id = "improved"
product = "solver-a"
harness = "versions/improved"
[[comparisons]]
id = "effect-a"
arms = ["stock", "improved"]
pool = "a"
`
	writeFile(t, filepath.Join(dir, "comparisons.toml"), spec, 0o644)
	s, err := LoadComparisonSpec(filepath.Join(dir, "comparisons.toml"))
	if err != nil || len(s.Arms) != 2 || s.Arms[0].HarnessPath != filepath.Join(dir, "versions", "stock") {
		t.Fatalf("spec: %v %+v", err, s)
	}
	for name, c := range map[string][2]string{
		"one arm":   {`arms = ["stock", "improved"]`, `arms = ["stock"]`},
		"dup arm":   {`id = "improved"`, `id = "stock"`},
		"bad split": {`split = "practice"`, `split = "reserved"`},
		"escape":    {`harness = "versions/stock"`, `harness = "../stock"`},
		"unknown":   {`pool = "a"`, "pool = \"a\"\nargs = [\"--x\"]"},
		"no arm":    {`arms = ["stock", "improved"]`, `arms = ["stock", "ghost"]`},
	} {
		if _, err := ParseComparisonSpec([]byte(strings.Replace(spec, c[0], c[1], 1)), dir); err == nil {
			t.Errorf("spec %s: accepted", name)
		}
	}
}
