package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	huml "github.com/knadh/koanf/parsers/huml"
	env "github.com/knadh/koanf/providers/env/v2"
	file "github.com/knadh/koanf/providers/file"
	koanf "github.com/knadh/koanf/v2"
)

type Config struct {
	ServerURL string `koanf:"server_url"`
	Token     string `koanf:"token"`
}

func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "config.huml"
	}
	return filepath.Join(home, ".config", "filemonk", "config.huml")
}

func Load(configPath string) (*Config, error) {
	k := koanf.New(".")

	if _, err := os.Stat(configPath); err == nil {
		if err := k.Load(file.Provider(configPath), huml.Parser()); err != nil {
			return nil, fmt.Errorf("failed to load config: %w", err)
		}
	}

	if err := k.Load(env.Provider(".", env.Opt{
		Prefix: "FILEMONK_",
		TransformFunc: func(key, value string) (string, any) {
			key = strings.ToLower(strings.TrimPrefix(key, "FILEMONK_"))
			return key, value
		},
	}), nil); err != nil {
		return nil, fmt.Errorf("failed to load env: %w", err)
	}

	var cfg Config
	if err := k.UnmarshalWithConf("", &cfg, koanf.UnmarshalConf{Tag: "koanf"}); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	return &cfg, nil
}

func Save(configPath string, cfg *Config) error {
	dir := filepath.Dir(configPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create config dir: %w", err)
	}

	content := fmt.Sprintf("server_url: %q\ntoken: %q\n", cfg.ServerURL, cfg.Token)

	if err := os.WriteFile(configPath, []byte(content), 0600); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}

	return nil
}

func (c *Config) IsConfigured() bool {
	return c.ServerURL != "" && c.Token != ""
}
