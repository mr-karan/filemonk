// Command filemonk is the FileMonk command-line client.
package main

import (
	"fmt"
	"os"

	"github.com/mr-karan/filemonk/internal/cli/commands"
	"github.com/mr-karan/filemonk/internal/cli/config"
)

var version = "dev"

func main() {
	configPath := config.DefaultConfigPath()

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to load config: %v\n", err)
		cfg = &config.Config{}
	}

	commands.Version = version

	app := commands.NewApp(cfg)
	if err := app.Run(os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
