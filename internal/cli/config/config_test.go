package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultConfigPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("failed to get home dir: %v", err)
	}

	expected := filepath.Join(home, ".config", "filemonk", "config.huml")
	got := DefaultConfigPath()

	if got != expected {
		t.Errorf("DefaultConfigPath() = %q, want %q", got, expected)
	}
}

func TestLoad_EmptyConfig(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.huml")

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.ServerURL != "" {
		t.Errorf("cfg.ServerURL = %q, want empty", cfg.ServerURL)
	}
	if cfg.Token != "" {
		t.Errorf("cfg.Token = %q, want empty", cfg.Token)
	}
}

func TestLoad_WithValues(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.huml")

	content := `server_url: "https://files.example.com"
token: "test-token-123"
`
	if err := os.WriteFile(configPath, []byte(content), 0600); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.ServerURL != "https://files.example.com" {
		t.Errorf("cfg.ServerURL = %q, want %q", cfg.ServerURL, "https://files.example.com")
	}
	if cfg.Token != "test-token-123" {
		t.Errorf("cfg.Token = %q, want %q", cfg.Token, "test-token-123")
	}
}

func TestSave(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.huml")

	cfg := &Config{
		ServerURL: "https://files.example.com",
		Token:     "my-secret-token",
	}

	if err := Save(configPath, cfg); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if loaded.ServerURL != cfg.ServerURL {
		t.Errorf("loaded.ServerURL = %q, want %q", loaded.ServerURL, cfg.ServerURL)
	}
	if loaded.Token != cfg.Token {
		t.Errorf("loaded.Token = %q, want %q", loaded.Token, cfg.Token)
	}
}

func TestSave_CreatesDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "subdir", "config.huml")

	cfg := &Config{
		ServerURL: "https://example.com",
	}

	if err := Save(configPath, cfg); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		t.Errorf("config file was not created at %s", configPath)
	}
}

func TestConfig_IsConfigured(t *testing.T) {
	tests := []struct {
		name string
		cfg  *Config
		want bool
	}{
		{
			name: "empty config",
			cfg:  &Config{},
			want: false,
		},
		{
			name: "only server_url",
			cfg:  &Config{ServerURL: "https://example.com"},
			want: false,
		},
		{
			name: "only token",
			cfg:  &Config{Token: "token"},
			want: false,
		},
		{
			name: "both set",
			cfg:  &Config{ServerURL: "https://example.com", Token: "token"},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.IsConfigured()
			if got != tt.want {
				t.Errorf("IsConfigured() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoad_EnvOverrides(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.huml")

	content := `server_url: "https://files.example.com"
token: "file-token"
`
	if err := os.WriteFile(configPath, []byte(content), 0600); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	t.Setenv("FILEMONK_SERVER_URL", "https://env.example.com")
	t.Setenv("FILEMONK_TOKEN", "env-token")

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.ServerURL != "https://env.example.com" {
		t.Errorf("cfg.ServerURL = %q, want %q (env override)", cfg.ServerURL, "https://env.example.com")
	}
	if cfg.Token != "env-token" {
		t.Errorf("cfg.Token = %q, want %q (env override)", cfg.Token, "env-token")
	}
}
