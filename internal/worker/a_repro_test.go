package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/gateway"
	"harness-builder/internal/products"
)

func dshMaxRules(t *testing.T) []gateway.Rule {
	t.Helper()
	desc, err := products.Lookup("dsh")
	if err != nil {
		t.Fatal(err)
	}
	paths, expected, names, err := products.ExpectedRules("m", map[string]any{"reasoning_effort": "max"}, desc.Settings)
	if err != nil {
		t.Fatal(err)
	}
	var out []gateway.Rule
	for _, p := range paths {
		out = append(out, gateway.Rule{Name: names[p], Path: p, Value: expected[p]})
	}
	return out
}

func claudeRules(t *testing.T, effort string, maxTokens any) []gateway.Rule {
	t.Helper()
	desc, err := products.Lookup("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]any{"reasoning_effort": effort, "max_output_tokens": maxTokens}
	paths, expected, names, err := products.ExpectedRules("m", st, desc.Settings)
	if err != nil {
		t.Fatal(err)
	}
	var out []gateway.Rule
	for _, p := range paths {
		out = append(out, gateway.Rule{Name: names[p], Path: p, Value: expected[p]})
	}
	return out
}

func runInvalidInDir(t *testing.T, sceneDir, runDir string, usage map[string]any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(usage)
	if err != nil {
		t.Fatal(err)
	}
	file(t, filepath.Join(runDir, "usage.json"), string(raw))
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(sceneDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWD) }()
	t.Setenv("HB_RUN", runDir)
	t.Setenv("HB_NO_MODEL", "")

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code, invErr := invalid()
	_ = w.Close()
	os.Stdout = oldStdout
	out, _ := io.ReadAll(r)
	_ = r.Close()
	if invErr != nil {
		t.Fatalf("invalid() error: %v", invErr)
	}
	return code, strings.TrimSpace(string(out))
}

func setupProductScene(t *testing.T, product, settingsJSON, extraSite, metaJSON string) (string, string) {
	t.Helper()
	scene := t.TempDir()
	runDir := t.TempDir()
	siteBody := fmt.Sprintf(`{"backend":"trusted-native","tasks_dir":"tasks","product_name":%q,"product_settings":"fixed.json"%s}`, product, extraSite)
	file(t, filepath.Join(scene, "site.json"), siteBody)
	file(t, filepath.Join(scene, "fixed.json"), fmt.Sprintf(`{"model":"m","settings":%s}`, settingsJSON))
	file(t, filepath.Join(runDir, "out/meta.json"), metaJSON)
	return scene, runDir
}

func setupDSHRunScene(t *testing.T, extraSite string, metaJSON string) (string, string) {
	return setupProductScene(t, "dsh", `{"reasoning_effort":"max"}`, extraSite, metaJSON)
}

func startMockGateway(t *testing.T, handler http.HandlerFunc) (*gateway.Gateway, string) {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	g, err := gateway.New(gateway.Config{Solver: gateway.Endpoint{URL: up.URL, Key: "upstream"}})
	if err != nil {
		t.Fatal(err)
	}
	url, err := g.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Stop)
	return g, url
}

func sendJSON(t *testing.T, method, target, key, body string) int {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", key)
	if body != "" {
		req.Header.Set("content-type", "application/json")
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}
