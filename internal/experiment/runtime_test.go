package experiment

import (
	"harness-builder/internal/gateway"
	"testing"
)

func TestSeparateModelRouting(t *testing.T) {
	t.Setenv("TEST_SOLVER", "solver-token")
	t.Setenv("TEST_DEV", "dev-token")
	t.Setenv("TEST_DEV_URL", "https://dev.invalid")
	m := Object{"upstream_url": "https://solver.invalid", "upstream_key_env": "TEST_SOLVER", "upstream_auth_header": "authorization", "upstream_auth_prefix": "Bearer ", "developer_upstream_key_env": "TEST_DEV", "developer_upstream_url": "${TEST_DEV_URL}"}
	cfg, err := endpoints(m)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Developer == nil || cfg.Developer.Prefix != "Bearer " || cfg.Solver.Key != "solver-token" || cfg.Developer.Key != "dev-token" {
		t.Fatal("incorrect inherited auth")
	}
	m["developer_upstream_auth_header"] = "x-api-key"
	cfg, err = endpoints(m)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Developer == nil || *cfg.Developer != (gateway.Endpoint{URL: "https://dev.invalid", Key: "dev-token", Header: "x-api-key"}) || cfg.Solver.Prefix != "Bearer " {
		t.Fatal("incorrect developer auth override")
	}
	m["listen_host"] = "0.0.0.0"
	if _, err = endpoints(m); err == nil {
		t.Fatal("exposed gateway")
	}
}
