package executor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type mountFixture struct {
	root, home, project, state, hidden, scratch string
	policy                                      MountPolicy
}

func newMountFixture(t *testing.T) mountFixture {
	t.Helper()
	root := t.TempDir()
	f := mountFixture{
		root:    root,
		home:    t.TempDir(),
		project: filepath.Join(root, "project"),
		state:   filepath.Join(root, "state"),
		hidden:  filepath.Join(root, "project", "private", "tests"),
		scratch: filepath.Join(root, "state", "runs"),
	}
	for _, d := range []string{f.home, f.project, f.state, f.hidden, f.scratch,
		filepath.Join(f.home, ".ssh"), filepath.Join(f.project, "public"), filepath.Join(f.scratch, "r1", "work")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.policy = MountPolicy{
		Home:          f.home,
		Protected:     []string{f.project, f.state},
		Hidden:        []string{f.hidden},
		WritableRoots: []string{f.scratch},
		AllowedRoots:  []string{f.root},
	}
	return f
}

func TestValidateMountsAcceptsApprovedLayout(t *testing.T) {
	f := newMountFixture(t)
	got, err := ValidateMounts([]Mount{
		{Source: filepath.Join(f.project, "public"), Target: "/task", ReadOnly: true},
		{Source: filepath.Join(f.scratch, "r1", "work"), Target: "/work"},
	}, f.policy)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].ReadOnly || !got[0].ReadOnly {
		t.Fatalf("unexpected resolved mounts %+v", got)
	}
}

func TestValidateMountsRefusals(t *testing.T) {
	f := newMountFixture(t)
	sock := filepath.Join(f.root, "socks", "docker.sock")
	os.MkdirAll(filepath.Dir(sock), 0o755)
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(f.root, "loose", "id_ed25519")
	csock := filepath.Join(f.root, "socks", "containerd.sock")
	rsock := filepath.Join(f.root, "rt", "docker.sock")
	creds := filepath.Join(f.root, "loose", ".git-credentials")
	os.MkdirAll(filepath.Dir(rsock), 0o755)
	os.MkdirAll(filepath.Dir(creds), 0o755)
	for _, p := range []string{csock, rsock, creds} {
		os.WriteFile(p, nil, 0o600)
	}
	os.MkdirAll(filepath.Dir(key), 0o755)
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(f.root, "keys")
	os.MkdirAll(filepath.Join(keyDir, ".ssh"), 0o700)
	link := filepath.Join(f.root, "escape")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	ro := func(src, dst string) Mount { return Mount{Source: src, Target: dst, ReadOnly: true} }
	rw := func(src, dst string) Mount { return Mount{Source: src, Target: dst} }
	cases := map[string]struct {
		m    Mount
		want string
	}{
		"host docker socket":        {ro("/var/run/docker.sock", "/s"), "docker socket"},
		"run dir holding socket":    {ro("/var/run", "/s"), "docker socket"},
		"named docker socket":       {ro(sock, "/s"), "docker socket"},
		"containerd socket":         {ro(csock, "/s"), "docker socket"},
		"dir holding socket":        {ro(filepath.Dir(rsock), "/s"), "docker socket"},
		"git credentials":           {ro(creds, "/c"), "private key"},
		"docker socket target":      {ro(filepath.Join(f.project, "public"), "/var/run/docker.sock"), "docker socket"},
		"whole project":             {ro(f.project, "/p"), "protected"},
		"whole state":               {ro(f.state, "/p"), "protected"},
		"ancestor of state":         {ro(f.root, "/p"), "protected"},
		"host home":                 {ro(f.home, "/h"), "home"},
		"filesystem root":           {ro("/", "/h"), "home"},
		"ssh dir":                   {ro(filepath.Join(f.home, ".ssh"), "/h"), "private key"},
		"dir containing ssh":        {ro(keyDir, "/h"), "private key"},
		"key file":                  {ro(key, "/k"), "private key"},
		"hidden tests":              {ro(f.hidden, "/t"), "hidden"},
		"parent of hidden":          {ro(filepath.Dir(f.hidden), "/t"), "hidden"},
		"symlink escape":            {ro(link, "/e"), "outside"},
		"writable base mount":       {rw(filepath.Join(f.project, "public"), "/task"), "writable"},
		"writable scratch root":     {rw(f.scratch, "/work"), "writable"},
		"relative source":           {ro("project", "/p"), "absolute"},
		"relative target":           {ro(filepath.Join(f.project, "public"), "task"), "absolute"},
		"root target":               {ro(filepath.Join(f.project, "public"), "/"), "target"},
		"proc target":               {ro(filepath.Join(f.project, "public"), "/proc/x"), "target"},
		"comma in target":           {ro(filepath.Join(f.project, "public"), "/a,b"), "character"},
		"missing source":            {ro(filepath.Join(f.root, "nope"), "/n"), "source"},
		"dotdot target":             {ro(filepath.Join(f.project, "public"), "/a/../proc"), "target"},
		"writable without any root": {rw(filepath.Join(f.scratch, "r1", "work"), "/w"), ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := f.policy
			if name == "writable without any root" {
				p.WritableRoots = nil
				tc.want = "writable"
			}
			_, err := ValidateMounts([]Mount{tc.m}, p)
			if err == nil {
				t.Fatalf("mount %+v accepted", tc.m)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
	_, err := ValidateMounts([]Mount{
		ro(filepath.Join(f.project, "public"), "/x"),
		rw(filepath.Join(f.scratch, "r1", "work"), "/x"),
	}, f.policy)
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate target accepted: %v", err)
	}
}
