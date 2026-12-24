// Command basjoo is the single-binary entrypoint for the Basjoo server.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/web"
)

// Version is the build version reported by `basjoo version`.
var Version = "dev"

const usageText = `Usage: basjoo <command> [options]

Commands:
  serve          Start the Basjoo server (default)
  migrate        Apply the SQLite schema and migrations
  bootstrap-env  Prepare the project .env file
  healthcheck    Check a running server's /health endpoint
  version        Print the version

Options:
  --root <dir>   Project root for bootstrap-env
  --url <url>    Healthcheck URL
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-v":
			fmt.Fprintf(stdout, "basjoo %s\n", Version)
			return 0
		case "serve":
			return runServe(args[1:], stdout, stderr)
		case "migrate":
			return runMigrate(args[1:], stdout, stderr)
		case "bootstrap-env":
			return runBootstrapEnv(args[1:], stdout, stderr)
		case "healthcheck":
			return runHealthcheck(args[1:], stdout, stderr)
		}
		if !strings.HasPrefix(args[0], "-") {
			fmt.Fprintf(stderr, "basjoo: unknown command %q\n\n%s", args[0], usageText)
			return 2
		}
	}
	return runServe(args, stdout, stderr)
}

func runServe(args []string, stdout, stderr io.Writer) int {
	logger := log.New(stderr, "", log.LstdFlags)
	cfg := config.Load()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app, err := BuildApp(ctx, cfg)
	if err != nil {
		logger.Printf("basjoo: startup failed: %v", err)
		return 1
	}
	app.Start(ctx)

	tlsFiles := web.ResolveTLSFiles(cfg.SSLDir)
	if tlsFiles.Warning != "" {
		logger.Printf("TLS warning: %s", tlsFiles.Warning)
	}
	logger.Printf("Basjoo %s starting (vector_backend=%s, crawler_mode=%s)", Version, cfg.VectorBackend, cfg.CrawlerMode)

	newServer := func(addr string, handler http.Handler, tlsConfig *tls.Config) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           handler,
			TLSConfig:         tlsConfig,
			ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout:       120 * time.Second,
			WriteTimeout:      0, // SSE streams and WebSockets are long-lived.
		}
	}

	var servers []*http.Server
	var starters []func() error
	if tlsFiles.Enabled && cfg.HTTPSPort > 0 {
		tlsConfig, err := web.BuildTLSConfig(tlsFiles.CertPath, tlsFiles.KeyPath)
		if err != nil {
			logger.Printf("basjoo: TLS configuration failed: %v", err)
			closeApp(app, logger)
			return 1
		}
		httpsServer := newServer(fmt.Sprintf(":%d", cfg.HTTPSPort), app.Handler, tlsConfig)
		httpServer := newServer(fmt.Sprintf(":%d", cfg.AppPort),
			web.HTTPSRedirectHandler(cfg.ServerDomain, resolveHTTPSRedirectPort(cfg), app.Handler), nil)
		servers = append(servers, httpsServer, httpServer)
		starters = append(starters,
			func() error { return httpsServer.ListenAndServeTLS("", "") },
			func() error { return httpServer.ListenAndServe() },
		)
		logger.Printf("Listening on https://0.0.0.0:%d", cfg.HTTPSPort)
		logger.Printf("Listening on http://0.0.0.0:%d (redirecting to HTTPS)", cfg.AppPort)
	} else {
		server := newServer(fmt.Sprintf(":%d", cfg.AppPort), app.Handler, nil)
		servers = append(servers, server)
		starters = append(starters, server.ListenAndServe)
		logger.Printf("Listening on http://0.0.0.0:%d", cfg.AppPort)
	}

	errCh := make(chan error, len(starters))
	for _, start := range starters {
		fn := start
		go func() {
			if err := fn(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	exitCode := 0
	select {
	case <-ctx.Done():
		logger.Printf("Shutdown signal received")
	case err := <-errCh:
		logger.Printf("basjoo: HTTP server error: %v", err)
		exitCode = 1
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	for _, server := range servers {
		if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Printf("basjoo: HTTP shutdown error: %v", err)
		}
	}
	shutdownCancel()
	closeApp(app, logger)
	return exitCode
}

// resolveHTTPSRedirectPort returns the external HTTPS port used in
// HTTP-to-HTTPS redirect locations. PUBLIC_HTTPS_PORT lets a container bind
// HTTPS_PORT=8443 while redirects point at the published host port (443).
func resolveHTTPSRedirectPort(cfg *config.Config) int {
	if cfg.PublicHTTPSPort > 0 {
		return cfg.PublicHTTPSPort
	}
	return cfg.HTTPSPort
}

func closeApp(app *App, logger *log.Logger) {
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := app.Close(closeCtx); err != nil {
		logger.Printf("basjoo: application shutdown error: %v", err)
	}
}

func runMigrate(args []string, stdout, stderr io.Writer) int {
	cfg := config.Load()
	if err := ensureSQLiteParent(cfg.SQLitePath()); err != nil {
		fmt.Fprintf(stderr, "migrate: %v\n", err)
		return 1
	}
	sqlDB, err := db.Open(cfg.DatabaseURL)
	if err != nil {
		fmt.Fprintf(stderr, "migrate: open database: %v\n", err)
		return 1
	}
	defer sqlDB.Close()

	ctx := context.Background()
	if err := db.InitSchema(ctx, sqlDB); err != nil {
		fmt.Fprintf(stderr, "migrate: init schema: %v\n", err)
		return 1
	}
	if err := db.RunMigrations(ctx, sqlDB); err != nil {
		fmt.Fprintf(stderr, "migrate: run migrations: %v\n", err)
		return 1
	}
	if err := db.InitBootstrap(ctx, sqlDB, cfg); err != nil {
		fmt.Fprintf(stderr, "migrate: bootstrap: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "SQLite migration check completed")
	return 0
}

func ensureSQLiteParent(path string) error {
	path = strings.TrimSpace(path)
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file::memory:") {
		return nil
	}
	return os.MkdirAll(filepath.Dir(path), 0o755)
}

func runBootstrapEnv(args []string, stdout, stderr io.Writer) int {
	root, provided, err := parseOptionalFlag(args, "--root")
	if err != nil {
		fmt.Fprintf(stderr, "bootstrap-env: %v\n", err)
		return 2
	}
	if !provided || strings.TrimSpace(root) == "" {
		root = strings.TrimSpace(os.Getenv("BASJOO_PROJECT_ROOT"))
	}
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "bootstrap-env: resolve working directory: %v\n", err)
			return 1
		}
		root = cwd
	}
	path, err := config.EnsureProjectEnvFile(root)
	if err != nil {
		fmt.Fprintf(stderr, "bootstrap-env: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Prepared %s\n", path)
	return 0
}

func runHealthcheck(args []string, stdout, stderr io.Writer) int {
	targetURL, provided, err := parseOptionalFlag(args, "--url")
	if err != nil {
		fmt.Fprintf(stderr, "healthcheck: %v\n", err)
		return 2
	}
	if !provided || strings.TrimSpace(targetURL) == "" {
		port := strings.TrimSpace(os.Getenv("APP_PORT"))
		if port == "" {
			port = "8000"
		} else if parsed, err := strconv.Atoi(port); err != nil || parsed <= 0 {
			port = "8000"
		}
		targetURL = fmt.Sprintf("http://127.0.0.1:%s/health", port)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(targetURL)
	if err != nil {
		fmt.Fprintf(stderr, "healthcheck: request failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		fmt.Fprintf(stderr, "healthcheck: read response: %v\n", err)
		return 1
	}
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(stderr, "healthcheck: unexpected status %s\n", resp.Status)
		return 1
	}
	var payload struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		fmt.Fprintf(stderr, "healthcheck: invalid JSON response: %v\n", err)
		return 1
	}
	if payload.Status != "healthy" {
		fmt.Fprintf(stderr, "healthcheck: status %q is not healthy\n", payload.Status)
		return 1
	}
	return 0
}

func parseOptionalFlag(args []string, flag string) (string, bool, error) {
	prefix := flag + "="
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == flag {
			if i+1 >= len(args) {
				return "", false, fmt.Errorf("%s requires a value", flag)
			}
			return args[i+1], true, nil
		}
		if strings.HasPrefix(arg, prefix) {
			return strings.TrimPrefix(arg, prefix), true, nil
		}
	}
	return "", false, nil
}
