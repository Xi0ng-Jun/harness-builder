package site

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestPreviewCreateReuse(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HB_SITE", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SERVICE_KEY", "private-canary")
	t.Setenv("SERVICE_URL", "https://private-canary.invalid")
	opts := Options{Local: true, URL: "SERVICE_URL", Key: "SERVICE_KEY", Auth: "bearer", Model: "model '日本語'"}
	row, err := Prepare(root, opts)
	check(t, err)
	path := filepath.Join(root, "site.toml")
	if row["site"] != path || row["ready"] != false || row["created"] != false || row["next_action"] != "confirm_site" || row["url_configured"] != true || row["key_configured"] != true {
		t.Fatal(row)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("preview wrote site")
	}
	if !slices.Equal(row["next_command"].([]string), []string{"hb-host", "prepare", "--local", "--apply", "--key-env", opts.Key, "--url-env", opts.URL, "--auth", opts.Auth, "--model", opts.Model}) {
		t.Fatal(row)
	}
	opts.Apply = true
	row, err = Prepare(root, opts)
	check(t, err)
	if row["ready"] != true || row["created"] != true || row["next_action"] != "connect" {
		t.Fatal(row)
	}
	raw, err := os.ReadFile(path)
	check(t, err)
	info, err := os.Stat(path)
	check(t, err)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	output, err := json.Marshal(row)
	check(t, err)
	if strings.Contains(string(raw)+string(output)+Describe(row), "private-canary") {
		t.Fatal("leaked a value")
	}
	s, err := Load(path)
	check(t, err)
	if !s.Products["portable"].Builtin || s.Models["upstream_auth_prefix"] != "Bearer " || s.DefaultModel != opts.Model || s.Raw["models"].(table)["auth"] != "bearer" {
		t.Fatal(s)
	}
	check(t, os.WriteFile(filepath.Join(root, "project.toml"), nil, 0600))
	row, err = Prepare(root, opts)
	check(t, err)
	if row["created"] != false || row["next_action"] != "plan" {
		t.Fatal(row)
	}
	for _, o := range []Options{{Auth: "x-api-key"}, {Key: "OTHER"}, {URL: "OTHER"}, {Model: "another"}} {
		o.Apply = true
		if _, err = Prepare(root, o); err == nil || !strings.HasPrefix(err.Error(), "SITE_CONFLICT:") {
			t.Fatal(o, err)
		}
	}
	after, err := os.ReadFile(path)
	check(t, err)
	if !bytes.Equal(raw, after) {
		t.Fatal("existing site changed")
	}
}

func TestSiteSelection(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HB_SITE", "")
	row, err := Prepare(root, Options{Apply: true})
	check(t, err)
	global := filepath.Join(home, ".config/harness-builder/site.toml")
	if row["site"] != global {
		t.Fatal(row)
	}
	local := filepath.Join(root, "site.toml")
	_, err = Prepare(root, Options{Local: true, Apply: true})
	check(t, err)
	got, _, err := Find(root, "", false)
	check(t, err)
	if got != local {
		t.Fatal(got)
	}
	t.Setenv("HB_SITE", global)
	got, _, err = Find(root, "", false)
	check(t, err)
	if got != global {
		t.Fatal(got)
	}
	got, _, err = Find(root, "site.toml", false)
	check(t, err)
	if got != local {
		t.Fatal(got)
	}
	if _, _, err = Find(root, "", true); err == nil {
		t.Fatal("ignored HB_SITE")
	}
	if _, _, err = Find(root, "missing", false); err == nil {
		t.Fatal("ignored --site")
	}
	t.Setenv("HB_SITE", "")
	other := t.TempDir()
	check(t, os.Symlink(global, filepath.Join(other, "site.toml")))
	if _, err = Prepare(other, Options{Apply: true, Local: true}); err == nil {
		t.Fatal("followed local link")
	}
}

func TestExclusivePublish(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "site.toml")
	results := make(chan error, 12)
	for i := range cap(results) {
		go func() { results <- publish(path, []byte(fmt.Sprintf("model = '%d'", i))) }()
	}
	successes := 0
	for range cap(results) {
		err := <-results
		if err == nil {
			successes++
		} else if !errors.Is(err, os.ErrExist) {
			t.Error(err)
		}
	}
	entries, err := os.ReadDir(root)
	check(t, err)
	if successes != 1 || len(entries) != 1 || entries[0].Name() != "site.toml" {
		t.Fatal(successes, entries)
	}
}

func TestRejectInvalidSite(t *testing.T) {
	const base = `backend="trusted-native"
reserve_seconds=1
stop_grace_seconds=10
gateway_wait_share_max=0.1
[models]
upstream_url="${SERVICE_URL}"
upstream_key_env="KEY"
auth="bearer"
[developer]
args=[]
[products.portable]
builtin=true
`
	_, err := Parse("site.toml", []byte(base))
	check(t, err)
	for _, pair := range [][2]string{{"trusted-native", "legacy"}, {"reserve_seconds=1", "reserve_seconds=nan"}, {"reserve_seconds=1", "reserve_seconds=true"}, {"stop_grace_seconds=10", "stop_grace_seconds=0"}, {"0.1", "1.01"}, {"0.1", "inf"}, {"KEY", "private-canary"}, {"upstream_url", "UPSTREAM_URL"}, {"auth=", "upstream_auth_header='other'\nauth="}, {"bearer", "unknown"}, {"args=[]", "args=[1]"}, {"builtin=true", "builtin=1"}, {"builtin=true", "builtin=true\npath='old'"}, {"builtin=true", "builtin=true\nbuiltin=true"}, {"[developer]", "[developer]\nimage='legacy'"}} {
		raw := strings.Replace(base, pair[0], pair[1], 1)
		if _, err := Parse("site.toml", []byte(raw)); err == nil || strings.Contains(err.Error(), "private-canary") {
			t.Error(pair, err)
		}
	}
	for _, o := range []Options{{Key: "VAR", URL: "VAR"}, {Key: "private-canary"}, {URL: "https://private-canary.invalid"}} {
		if _, err := o.draft(); err == nil || strings.Contains(err.Error(), "private-canary") {
			t.Error(o, err)
		}
	}
}

func TestAddress(t *testing.T) {
	t.Setenv("SITE_TEST_URL", "https://example.invalid")
	t.Setenv("EMPTY", "")
	for _, addr := range []string{"${SITE_TEST_URL}/v1", "${HB_MISSING_TEST_NAME:-http://localhost:8080}"} {
		if !URLConfigured(addr) {
			t.Fatal(addr)
		}
	}
	for _, addr := range []string{"${EMPTY:-https://empty.invalid}", "http://user:pass@host", "${MISSING_TEST_HB_URL}", "file:///path", "https://"} {
		if URLConfigured(addr) {
			t.Fatal(addr)
		}
	}
}
