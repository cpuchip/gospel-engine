package config

import "testing"

func TestMCPOAuthConfigDefaults(t *testing.T) {
	t.Setenv("MCP_OAUTH", "")
	t.Setenv("PUBLIC_BASE_URL", "")
	t.Setenv("GOOGLE_REDIRECT_URL", "https://engine.ibeco.me/auth/google/callback")
	t.Setenv("MCP_OAUTH_EXTRA_REDIRECTS", " https://a.example/cb , https://b.example/cb ")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MCPOAuth {
		t.Error("MCPOAuth should default to false")
	}
	if cfg.PublicBaseURL != "https://engine.ibeco.me" {
		t.Errorf("PublicBaseURL = %q, want https://engine.ibeco.me", cfg.PublicBaseURL)
	}
	if len(cfg.MCPOAuthExtraRedirects) != 2 || cfg.MCPOAuthExtraRedirects[0] != "https://a.example/cb" || cfg.MCPOAuthExtraRedirects[1] != "https://b.example/cb" {
		t.Errorf("MCPOAuthExtraRedirects = %#v", cfg.MCPOAuthExtraRedirects)
	}

	t.Setenv("MCP_OAUTH", "true")
	t.Setenv("PUBLIC_BASE_URL", "https://custom.example/")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.MCPOAuth {
		t.Error("MCPOAuth should be true when MCP_OAUTH=true")
	}
	if cfg.PublicBaseURL != "https://custom.example" {
		t.Errorf("PublicBaseURL = %q, want https://custom.example", cfg.PublicBaseURL)
	}
}
