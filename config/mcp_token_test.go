package config

import "testing"

func TestMCPTokenIsOffUnlessSet(t *testing.T) {
	t.Setenv("MCP_TOKEN", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCPToken != "" {
		t.Fatal("MCP_TOKEN unset but a token is set")
	}
}

func TestMCPTokenMustBeLongEnough(t *testing.T) {
	t.Setenv("MCP_TOKEN", "short-token")
	if _, err := Load(); err == nil {
		t.Fatal("a short MCP_TOKEN was accepted")
	}
	t.Setenv("MCP_TOKEN", "  0123456789abcdef0123456789abcdef  ")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCPToken != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("token not trimmed: %q", cfg.MCPToken)
	}
}
