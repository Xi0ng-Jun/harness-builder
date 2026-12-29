package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fakeDockerScript = `#!/bin/sh
D='@DIR@'
printf '%s\n' "$*" >> "$D/calls.log"
for last; do :; done
case "$1" in
create)
  if [ -e /dev/fd/3 ]; then cat /dev/fd/3 > "$D/create.envfile"; fi
  env > "$D/create.env"
  if [ -f "$D/create.fail" ]; then echo "create failed" >&2; exit 1; fi
  cat "$D/create.id"; echo ;;
inspect)
  if [ -f "$D/inspect-$last.json" ]; then cat "$D/inspect-$last.json"
  else echo "[]"; echo "Error: No such object: $last" >&2; exit 1; fi ;;
start)
  if [ -f "$D/after-$last.json" ]; then cp "$D/after-$last.json" "$D/tmp.json"; mv "$D/tmp.json" "$D/inspect-$last.json"; fi
  if [ -f "$D/start.sh" ]; then . "$D/start.sh"; fi
  exit 0 ;;
kill)
  if [ -f "$D/late-$last.json" ]; then cp "$D/late-$last.json" "$D/tmp.json"; mv "$D/tmp.json" "$D/inspect-$last.json"; fi
  exit 0 ;;
rm)
  if [ -f "$D/rm.fail" ]; then echo "rm failed" >&2; exit 1; fi
  rm -f "$D/inspect-$last.json"; exit 0 ;;
*) echo "unexpected $1" >&2; exit 64 ;;
esac
`

type dockerFixture struct {
	t          *testing.T
	dir, bin   string
	id         string
	mf         mountFixture
	spec       Spec
	stdout     bytes.Buffer
	onStartHit atomic.Int32
}

func newDockerFixture(t *testing.T) *dockerFixture {
	t.Helper()
	f := &dockerFixture{t: t, dir: t.TempDir(), id: strings.Repeat("c", 64), mf: newMountFixture(t)}
	f.bin = filepath.Join(f.dir, "docker")
	script := strings.ReplaceAll(fakeDockerScript, "@DIR@", f.dir)
	if err := os.WriteFile(f.bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("create.id", f.id)
	f.spec = Spec{
		ID: "run-7", Role: "solver", Backend: "docker", ImageID: "sha256:" + strings.Repeat("a", 64),
		WorkDir: "/work", Argv: []string{"/bin/agent", "--go"}, Env: []string{"HB_MODEL_KEY=hb-secret-value"},
		Mounts: []Mount{
			{Source: filepath.Join(f.mf.project, "public"), Target: "/task", ReadOnly: true},
			{Source: filepath.Join(f.mf.scratch, "r1", "work"), Target: "/work"},
		},
		CPUs: 1.5, MemoryMiB: 512, PIDs: 128, Timeout: 5 * time.Second,
		StateDir: f.mf.state, Owner: "hb-test-owner", User: "1000:1000", DockerBin: f.bin,
		Policy: f.mf.policy, KillGrace: 200 * time.Millisecond, Stdout: &f.stdout,
	}
	f.setInspect(f.goodInspect())
	return f
}

func (f *dockerFixture) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *dockerFixture) goodInspect() inspectDoc {
	pids := f.spec.PIDs
	var d inspectDoc
	d.ID, d.Name, d.Image = f.id, "/hb-run-7", f.spec.ImageID
	d.State.StartedAt = "0001-01-01T00:00:00Z"
	d.Config.User = f.spec.User
	d.Config.Entrypoint, d.Config.Cmd, d.Config.WorkingDir = f.spec.Argv[:1], f.spec.Argv[1:], f.spec.WorkDir
	d.Config.Labels = map[string]string{LabelOwner: f.spec.Owner, LabelRun: f.spec.ID, LabelState: StateLabel(f.spec.StateDir)}
	h := &d.HostConfig
	h.NetworkMode, h.NanoCpus, h.Memory, h.MemorySwap, h.PidsLimit = "none", 1_500_000_000, 512<<20, 512<<20, &pids
	h.ReadonlyRootfs, h.CapDrop, h.SecurityOpt = true, []string{"ALL"}, []string{"no-new-privileges"}
	for _, m := range f.spec.Mounts {
		d.Mounts = append(d.Mounts, inspectMount{Type: "bind", Source: m.Source, Destination: m.Target, RW: !m.ReadOnly})
	}
	return d
}

func (f *dockerFixture) docJSON(d inspectDoc) string {
	raw, err := json.Marshal([]inspectDoc{d})
	if err != nil {
		f.t.Fatal(err)
	}
	return string(raw)
}

func (f *dockerFixture) setInspect(d inspectDoc) { f.write("inspect-"+f.id+".json", f.docJSON(d)) }

func (f *dockerFixture) setAfter(exit int) {
	d := f.goodInspect()
	d.State.StartedAt, d.State.FinishedAt, d.State.ExitCode = "2026-12-28T10:00:00Z", "2026-12-28T10:00:01Z", exit
	f.write("after-"+f.id+".json", f.docJSON(d))
}

func (f *dockerFixture) calls() []string {
	raw, err := os.ReadFile(filepath.Join(f.dir, "calls.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func (f *dockerFixture) countCalls(prefix string) int {
	n := 0
	for _, c := range f.calls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *dockerFixture) prepare() (Prepared, error) {
	return Docker{}.Prepare(context.Background(), f.spec)
}

func (f *dockerFixture) onStart(time.Time) (time.Time, error) {
	f.onStartHit.Add(1)
	return time.Time{}, nil
}
