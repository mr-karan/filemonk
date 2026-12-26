// Command server is the FileMonk HTTP server. It serves the JSON API,
// WebDAV, and the server-rendered frontend from a single binary.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lmittmann/tint"

	"github.com/mr-karan/filemonk/internal/app"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/database"
)

var (
	configPath = flag.String("config", "", "path to HUML config file")
	migrate    = flag.Bool("migrate", false, "run database migrations, then exit")

	createAdminEmail = flag.String("create-admin", "", "create or update an administrator with this email, then exit (password from "+config.AdminPasswordEnv+")")
	createAdminName  = flag.String("admin-name", "", "display name for -create-admin (defaults to the email)")
	createAdminIsAdm = flag.Bool("admin", true, "whether -create-admin grants administrator rights")
	showVersion      = flag.Bool("version", false, "print the FileMonk server version and exit")

	version = "dev"
)

func main() {
	flag.Parse()

	if *showVersion {
		fmt.Printf("filemonk-server %s\n", version)
		return
	}

	// The logger before config is read, which is the one that reports a config
	// that cannot be read. Its format is guessed from whether a person is
	// watching: log.format is not known yet, and a stack of JSON at a terminal
	// is a poor way to be told a file has a typo in it.
	logger := slog.New(bootstrapHandler())
	slog.SetDefault(logger)

	if *migrate {
		if *createAdminEmail != "" {
			logger.Error("-migrate and -create-admin are separate commands")
			os.Exit(1)
		}
		if err := runMigrations(logger); err != nil {
			logger.Error("migration command failed", "error", err)
			os.Exit(1)
		}
		return
	}

	if *createAdminEmail != "" {
		if err := createAdmin(logger, *createAdminEmail, *createAdminName, *createAdminIsAdm); err != nil {
			logger.Error("failed to create administrator", "error", err)
			os.Exit(1)
		}
		return
	}

	if err := run(); err != nil {
		// slog.Default, not the bootstrap logger: run replaces it once
		// log.format is known, and the last line the operator sees should be
		// in the format they configured rather than the one used before the
		// config was read.
		slog.Default().Error("server exited with error", "error", err)
		os.Exit(1)
	}
}

func runMigrations(logger *slog.Logger) error {
	cfg, err := config.LoadDatabase(*configPath)
	if err != nil {
		return fmt.Errorf("failed to load migration config: %w", err)
	}
	return database.RunMigrations(logger, cfg.URL)
}

func run() error {
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	logLevel := slog.LevelInfo
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	}
	// JSON is the production interface: stdout is collected into the log
	// platform, and a machine reads it. "text" is for a person watching a
	// terminal, and slog's own text handler is logfmt — correct, and hard to
	// scan when every line carries a trace ID and eight attributes.
	var logHandler slog.Handler
	if cfg.Log.Format == "text" {
		logHandler = tint.NewTextHandler(os.Stdout, &tint.Options{
			Level:      logLevel,
			TimeFormat: "15:04:05.000",
			// Colour only when something is there to render it. Piped into a
			// file or a collector, escape codes are noise that breaks grep.
			NoColor: !isTerminal(os.Stdout),
		})
	} else {
		logHandler = slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})
	}
	logger := slog.New(logHandler)
	slog.SetDefault(logger)

	logger.Info("starting FileMonk server", "version", version)
	for _, unknown := range cfg.UnknownKeys() {
		logger.Warn("ignoring an unknown key in the config file",
			"key", unknown.Path, "known_keys", strings.Join(unknown.Known, ", "))
	}

	ctx := context.Background()
	db, err := app.OpenDatabase(ctx, cfg.Database, logger)
	if err != nil {
		return err
	}
	application, err := app.New(ctx, cfg, db, app.Options{Logger: logger, Version: version})
	if err != nil {
		return err
	}
	defer application.Close()

	logger.Info("database connected")

	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)

	srv := &http.Server{
		Addr:              addr,
		Handler:           application.Router,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout(),
		IdleTimeout:       cfg.Server.IdleTimeout,
		// Do not set ReadTimeout or WriteTimeout globally. Those deadlines cover
		// the entire body or response and cut off legitimate large uploads and
		// downloads at a fixed wall-clock time. ReadHeaderTimeout protects request
		// headers; middleware applies an absolute deadline to ordinary bodies and
		// renewable idle/minimum-rate deadlines to streaming uploads.
		BaseContext: func(_ net.Listener) context.Context {
			return ctx
		},
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(quit)

	// A listener that fails to start or dies ends the process with an error,
	// so a supervisor sees a failure rather than a clean exit.
	serveErr := make(chan error, 2)
	go func() {
		logger.Info("HTTP server listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- fmt.Errorf("HTTP server: %w", err)
		}
	}()

	// Metrics get their own listener so the public hostname never serves
	// them. Losing it stops the server: a scrape target that silently vanishes
	// looks like a healthy instance with no traffic.
	var metricsSrv *http.Server
	if application.MetricsRouter != nil {
		metricsSrv = &http.Server{
			Addr:              cfg.Features.MetricsAddr,
			Handler:           application.MetricsRouter,
			ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout(),
		}
		go func() {
			logger.Info("metrics server listening", "addr", cfg.Features.MetricsAddr)
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErr <- fmt.Errorf("metrics server: %w", err)
			}
		}()
	}

	var runErr error
	select {
	case sig := <-quit:
		logger.Info("shutting down", "signal", sig)
	case runErr = <-serveErr:
		logger.Error("shutting down after listener failure", "error", runErr)
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	// The public server drains first and gets the whole deadline: it carries
	// uploads and downloads. A stalled scrape must not eat into that.
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
		if metricsSrv != nil {
			_ = metricsSrv.Close()
		}
		return fmt.Errorf("graceful shutdown failed: %w", err)
	}
	if metricsSrv != nil {
		metricsCtx, metricsCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := metricsSrv.Shutdown(metricsCtx); err != nil {
			_ = metricsSrv.Close()
		}
		metricsCancel()
	}
	if runErr != nil {
		application.Close()
		return runErr
	}
	application.Close()

	logger.Info("server stopped")
	return nil
}

// isTerminal reports whether f is attached to something that can render colour.
//
// A stat rather than a dependency: the one thing this needs to know is whether
// the file is a character device, and every unix pipe, file and socket is not.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func bootstrapHandler() slog.Handler {
	if isTerminal(os.Stdout) {
		return tint.NewTextHandler(os.Stdout, &tint.Options{
			Level:      slog.LevelInfo,
			TimeFormat: "15:04:05.000",
		})
	}
	return slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
}
