package commands

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/urfave/cli/v2"

	"github.com/mr-karan/filemonk/internal/cli/client"
	"github.com/mr-karan/filemonk/internal/cli/config"
)

var Version = "dev"

// writeOut prints command output. If the app's output stream is broken,
// reporting the failure would mean writing to that same broken stream, so
// the error is deliberately discarded here rather than at every call site.
func writeOut(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

var configFlag = &cli.StringFlag{
	Name:    "config",
	Aliases: []string{"c"},
	Usage:   "config file path",
	Value:   config.DefaultConfigPath(),
}

func NewApp(cfg *config.Config) *cli.App {
	return &cli.App{
		Name:    "filemonk",
		Usage:   "CLI for FileMonk file sharing",
		Version: Version,
		Flags: []cli.Flag{
			configFlag,
		},
		Commands: []*cli.Command{
			authCommand(cfg),
			lsCommand(cfg),
			uploadCommand(cfg),
			downloadCommand(cfg),
			rmCommand(cfg),
			mkdirCommand(cfg),
		},
	}
}

func authCommand(cfg *config.Config) *cli.Command {
	return &cli.Command{
		Name:  "auth",
		Usage: "authentication commands",
		Subcommands: []*cli.Command{
			{
				Name:  "login",
				Usage: "login with a personal access token",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "token",
						Aliases:  []string{"t"},
						Usage:    "personal access token",
						Required: true,
					},
					&cli.StringFlag{
						Name:     "server",
						Aliases:  []string{"s"},
						Usage:    "server URL",
						Required: true,
					},
				},
				Action: func(c *cli.Context) error {
					configPath := c.String("config")
					token := c.String("token")
					server := c.String("server")

					cfg.Token = token
					cfg.ServerURL = server

					if err := config.Save(configPath, cfg); err != nil {
						return fmt.Errorf("failed to save config: %w", err)
					}

					writeOut(c.App.Writer, "Logged in successfully\n")
					return nil
				},
			},
			{
				Name:  "logout",
				Usage: "clear saved credentials",
				Action: func(c *cli.Context) error {
					configPath := c.String("config")

					cfg.Token = ""
					if err := config.Save(configPath, cfg); err != nil {
						return fmt.Errorf("failed to save config: %w", err)
					}

					writeOut(c.App.Writer, "Logged out successfully\n")
					return nil
				},
			},
			{
				Name:  "whoami",
				Usage: "show current user",
				Action: func(c *cli.Context) error {
					if err := requireAuth(cfg); err != nil {
						return err
					}

					cl := client.New(cfg.ServerURL, cfg.Token)
					user, err := cl.WhoAmI(c.Context)
					if err != nil {
						return fmt.Errorf("failed to get user: %w", err)
					}

					writeOut(c.App.Writer, "Name:  %s\nEmail: %s\nID:    %s\n", user.Name, user.Email, user.ID)
					return nil
				},
			},
		},
	}
}

func lsCommand(cfg *config.Config) *cli.Command {
	return &cli.Command{
		Name:      "ls",
		Usage:     "list projects or files",
		ArgsUsage: "[project[/path]]",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "long",
				Aliases: []string{"l"},
				Usage:   "use long listing format",
			},
		},
		Action: func(c *cli.Context) error {
			if err := requireAuth(cfg); err != nil {
				return err
			}

			cl := client.New(cfg.ServerURL, cfg.Token)
			long := c.Bool("long")

			if c.NArg() == 0 {
				return listProjects(c.App.Writer, cl, long)
			}

			arg := c.Args().First()
			parts := strings.SplitN(arg, "/", 2)
			projectSlug := parts[0]
			path := ""
			if len(parts) > 1 {
				path = parts[1]
			}

			return listFiles(c.App.Writer, cl, projectSlug, path, long)
		},
	}
}

func listProjects(w io.Writer, cl *client.Client, long bool) error {
	projects, err := cl.ListProjects(context.Background())
	if err != nil {
		return fmt.Errorf("failed to list projects: %w", err)
	}

	if long {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		writeOut(tw, "SLUG\tNAME\tID\n")
		for _, p := range projects {
			writeOut(tw, "%s\t%s\t%s\n", p.Slug, p.Name, p.ID)
		}
		_ = tw.Flush()
	} else {
		for _, p := range projects {
			writeOut(w, "%s\n", p.Slug)
		}
	}

	return nil
}

func listFiles(w io.Writer, cl *client.Client, projectSlug, path string, long bool) error {
	ctx := context.Background()
	folderID := ""
	if path != "" {
		id, itemType, err := cl.ResolveFilePath(ctx, projectSlug, path)
		if err != nil {
			return err
		}
		if itemType != "folder" {
			return fmt.Errorf("not a directory: %s", path)
		}
		folderID = id
	}

	result, err := cl.ListFiles(ctx, projectSlug, folderID)
	if err != nil {
		return fmt.Errorf("failed to list files: %w", err)
	}

	if long {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		writeOut(tw, "TYPE\tSIZE\tNAME\n")
		for _, f := range result.Folders {
			writeOut(tw, "d\t-\t%s/\n", f.Name)
		}
		for _, f := range result.Files {
			writeOut(tw, "-\t%s\t%s\n", formatSize(f.Size), f.Name)
		}
		_ = tw.Flush()
	} else {
		for _, f := range result.Folders {
			writeOut(w, "%s/\n", f.Name)
		}
		for _, f := range result.Files {
			writeOut(w, "%s\n", f.Name)
		}
	}

	return nil
}

func uploadCommand(cfg *config.Config) *cli.Command {
	return &cli.Command{
		Name:      "upload",
		Usage:     "upload files",
		ArgsUsage: "<source> <project[/path]>",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "recursive",
				Aliases: []string{"r"},
				Usage:   "upload directories recursively",
			},
		},
		Action: func(c *cli.Context) error {
			if err := requireAuth(cfg); err != nil {
				return err
			}

			if c.NArg() < 2 {
				return fmt.Errorf("usage: filemonk upload <source> <project[/path]>")
			}

			source := c.Args().Get(0)
			dest := c.Args().Get(1)
			recursive := c.Bool("recursive")

			parts := strings.SplitN(dest, "/", 2)
			projectSlug := parts[0]
			destPath := ""
			if len(parts) > 1 {
				destPath = parts[1]
			}

			cl := client.New(cfg.ServerURL, cfg.Token)

			folderID := ""
			if destPath != "" {
				id, itemType, err := cl.ResolveFilePath(c.Context, projectSlug, destPath)
				if err == nil && itemType == "folder" {
					folderID = id
				}
			}

			info, err := os.Stat(source)
			if err != nil {
				return fmt.Errorf("failed to stat source: %w", err)
			}

			if info.IsDir() {
				if !recursive {
					return fmt.Errorf("source is a directory, use -r flag")
				}
				return uploadDir(c.App.Writer, cl, projectSlug, folderID, source)
			}

			file, err := cl.Upload(c.Context, projectSlug, folderID, source)
			if err != nil {
				return fmt.Errorf("upload failed: %w", err)
			}

			writeOut(c.App.Writer, "Uploaded: %s\n", file.Name)
			return nil
		},
	}
}

func uploadDir(w io.Writer, cl *client.Client, projectSlug, parentID, dirPath string) error {
	ctx := context.Background()
	return filepath.Walk(dirPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		relPath, _ := filepath.Rel(dirPath, path)
		if relPath == "." {
			return nil
		}

		if info.IsDir() {
			folder, err := cl.CreateFolder(ctx, projectSlug, parentID, info.Name())
			if err != nil {
				return fmt.Errorf("failed to create folder %s: %w", info.Name(), err)
			}
			writeOut(w, "Created folder: %s\n", folder.Name)
			return nil
		}

		file, err := cl.Upload(ctx, projectSlug, parentID, path)
		if err != nil {
			return fmt.Errorf("failed to upload %s: %w", path, err)
		}
		writeOut(w, "Uploaded: %s\n", file.Name)
		return nil
	})
}

func downloadCommand(cfg *config.Config) *cli.Command {
	return &cli.Command{
		Name:      "download",
		Usage:     "download a file",
		ArgsUsage: "<project/path> <destination>",
		Action: func(c *cli.Context) error {
			if err := requireAuth(cfg); err != nil {
				return err
			}

			if c.NArg() < 2 {
				return fmt.Errorf("usage: filemonk download <project/path> <destination>")
			}

			source := c.Args().Get(0)
			dest := c.Args().Get(1)

			parts := strings.SplitN(source, "/", 2)
			if len(parts) < 2 {
				return fmt.Errorf("invalid source path, expected project/path")
			}
			projectSlug := parts[0]
			filePath := parts[1]

			cl := client.New(cfg.ServerURL, cfg.Token)

			fileID, itemType, err := cl.ResolveFilePath(c.Context, projectSlug, filePath)
			if err != nil {
				return fmt.Errorf("file not found: %w", err)
			}
			if itemType != "file" {
				return fmt.Errorf("not a file: %s", filePath)
			}

			if err := cl.Download(c.Context, projectSlug, fileID, dest); err != nil {
				return fmt.Errorf("download failed: %w", err)
			}

			writeOut(c.App.Writer, "Downloaded: %s\n", dest)
			return nil
		},
	}
}

func rmCommand(cfg *config.Config) *cli.Command {
	return &cli.Command{
		Name:      "rm",
		Usage:     "delete a file or folder",
		ArgsUsage: "<project/path>",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "force",
				Aliases: []string{"f"},
				Usage:   "skip confirmation",
			},
		},
		Action: func(c *cli.Context) error {
			if err := requireAuth(cfg); err != nil {
				return err
			}

			if c.NArg() < 1 {
				return fmt.Errorf("usage: filemonk rm <project/path>")
			}

			target := c.Args().First()
			parts := strings.SplitN(target, "/", 2)
			if len(parts) < 2 {
				return fmt.Errorf("invalid path, expected project/path")
			}
			projectSlug := parts[0]
			filePath := parts[1]

			cl := client.New(cfg.ServerURL, cfg.Token)

			fileID, _, err := cl.ResolveFilePath(c.Context, projectSlug, filePath)
			if err != nil {
				return fmt.Errorf("not found: %w", err)
			}

			if err := cl.Delete(c.Context, projectSlug, fileID); err != nil {
				return fmt.Errorf("delete failed: %w", err)
			}

			writeOut(c.App.Writer, "Deleted: %s\n", filePath)
			return nil
		},
	}
}

func mkdirCommand(cfg *config.Config) *cli.Command {
	return &cli.Command{
		Name:      "mkdir",
		Usage:     "create a folder",
		ArgsUsage: "<project/path>",
		Action: func(c *cli.Context) error {
			if err := requireAuth(cfg); err != nil {
				return err
			}

			if c.NArg() < 1 {
				return fmt.Errorf("usage: filemonk mkdir <project/path>")
			}

			target := c.Args().First()
			parts := strings.SplitN(target, "/", 2)
			if len(parts) < 2 {
				return fmt.Errorf("invalid path, expected project/folder-name")
			}
			projectSlug := parts[0]
			folderPath := parts[1]

			pathParts := strings.Split(folderPath, "/")
			folderName := pathParts[len(pathParts)-1]
			parentPath := strings.Join(pathParts[:len(pathParts)-1], "/")

			cl := client.New(cfg.ServerURL, cfg.Token)

			parentID := ""
			if parentPath != "" {
				id, itemType, err := cl.ResolveFilePath(c.Context, projectSlug, parentPath)
				if err != nil {
					return fmt.Errorf("parent folder not found: %w", err)
				}
				if itemType != "folder" {
					return fmt.Errorf("not a folder: %s", parentPath)
				}
				parentID = id
			}

			folder, err := cl.CreateFolder(c.Context, projectSlug, parentID, folderName)
			if err != nil {
				return fmt.Errorf("failed to create folder: %w", err)
			}

			writeOut(c.App.Writer, "Created: %s\n", folder.Name)
			return nil
		},
	}
}

func requireAuth(cfg *config.Config) error {
	if !cfg.IsConfigured() {
		return fmt.Errorf("not configured. Run 'filemonk auth login' first")
	}
	return nil
}

func formatSize(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}
