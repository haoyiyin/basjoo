// Command basjoo is the single-binary Basjoo server: the FastAPI-style HTTP
// API, embedded static assets, widget SDK and background schedulers assembled
// from the internal packages.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/api"
	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/docparse"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/llm"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/scheduler"
	"github.com/haoyiyin/basjoo/internal/vector"
	"github.com/haoyiyin/basjoo/internal/web"
	"github.com/haoyiyin/basjoo/internal/ws"
)

// App is the fully wired single-binary application: database, services, HTTP
// handler and background schedulers.
type App struct {
	Cfg       *config.Config
	DB        *sql.DB
	Handler   http.Handler
	Scheduler *scheduler.Manager
	Hub       *ws.Hub

	Enc           *crypto.Encryptor
	Vector        vector.Store
	TaskLock      *crawler.TaskLock
	Crawler       *crawler.Crawler
	KBService     *kb.KBService
	DocProcessor  *kb.DocumentProcessor
	Retrieval     *kb.RetrievalService
	QA            *kb.QAService
	URLService    *kb.URLService
	Attachments   *kb.AttachmentService
	ExampleSeeder *kb.ExampleSeeder
	APIServer     *api.Server

	disableSchedulers bool
}

type appOptions struct {
	spaFS              fs.FS
	staticFS           fs.FS
	frontendDir        string
	staticDir          string
	llmFactory         func(llm.FactoryParams) (llm.Service, error)
	probeEmbedding     func(ctx context.Context, provider, model, baseURL, apiKey string) (int, error)
	runAsync           func(fn func(context.Context))
	disableSchedulers  bool
	disableExampleSeed bool
}

// AppOption configures BuildApp.
type AppOption func(*appOptions)

// WithSPAFS supplies a custom SPA filesystem (already rooted at the SPA
// directory, e.g. containing index.html and assets/).
func WithSPAFS(fsys fs.FS) AppOption {
	return func(o *appOptions) { o.spaFS = fsys }
}

// WithStaticFS supplies a custom static filesystem containing sdk.js,
// widget-demo.html and basjoo-logo.png.
func WithStaticFS(fsys fs.FS) AppOption {
	return func(o *appOptions) { o.staticFS = fsys }
}

// WithFrontendDir overrides the SPA directory on disk.
func WithFrontendDir(dir string) AppOption {
	return func(o *appOptions) { o.frontendDir = dir }
}

// WithStaticDir overrides the directory containing static assets on disk.
func WithStaticDir(dir string) AppOption {
	return func(o *appOptions) { o.staticDir = dir }
}

// WithLLMFactory overrides the LLM provider factory (used by deterministic
// tests).
func WithLLMFactory(fn func(llm.FactoryParams) (llm.Service, error)) AppOption {
	return func(o *appOptions) { o.llmFactory = fn }
}

// WithProbeEmbedding overrides the KB embedding-dimension probe.
func WithProbeEmbedding(fn func(ctx context.Context, provider, model, baseURL, apiKey string) (int, error)) AppOption {
	return func(o *appOptions) { o.probeEmbedding = fn }
}

// WithRunAsync overrides the background runner used by KB routes.
func WithRunAsync(fn func(fn2 func(context.Context))) AppOption {
	return func(o *appOptions) { o.runAsync = fn }
}

// WithDisableSchedulers prevents Start from launching background schedulers.
func WithDisableSchedulers(disable bool) AppOption {
	return func(o *appOptions) { o.disableSchedulers = disable }
}

// WithDisableExampleSeed skips the automatic example-agent seeder hook.
func WithDisableExampleSeed(disable bool) AppOption {
	return func(o *appOptions) { o.disableExampleSeed = disable }
}

// BuildApp assembles the complete application from cfg and optional test
// seams.
func BuildApp(ctx context.Context, cfg *config.Config, opts ...AppOption) (*App, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg == nil {
		return nil, errors.New("config is required")
	}

	o := appOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	if cfg.RequireSecretKey {
		secret := strings.TrimSpace(cfg.SecretKey)
		if secret == "" || config.InsecureSecretValues[secret] {
			return nil, errors.New("SECRET_KEY is required and must not be an insecure default")
		}
	}

	if err := prepareAppDirectories(cfg); err != nil {
		return nil, err
	}

	sqlDB, err := db.Open(cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = sqlDB.Close()
		}
	}()

	if err := db.InitSchema(ctx, sqlDB); err != nil {
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := db.RunMigrations(ctx, sqlDB); err != nil {
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	if err := db.InitBootstrap(ctx, sqlDB, cfg); err != nil {
		return nil, fmt.Errorf("init bootstrap: %w", err)
	}

	enc := crypto.NewEncryptorFromConfig(cfg.EncryptionKey, cfg.EncryptionKeyFile)
	vec := vector.NewStore(cfg, sqlDB)
	hub := ws.NewHub()
	taskLock := crawler.NewTaskLock()
	cr := crawler.NewCrawler(cfg)
	parser := docparse.NewParser()

	kbSvc := kb.NewKBService(sqlDB, vec, cfg, enc, taskLock)
	docProc := kb.NewDocumentProcessor(sqlDB, vec, cfg, enc)
	retrieval := kb.NewRetrievalService(sqlDB, vec, enc)
	qaSvc := kb.NewQAService(sqlDB, vec, enc)
	urlSvc := kb.NewURLService(sqlDB, vec, docProc, cr, taskLock, cfg)
	attSvc := kb.NewAttachmentService(sqlDB, parser, cfg.ChatAttachmentsRoot)
	exampleSeeder := kb.NewExampleSeeder(sqlDB, kbSvc, urlSvc, cfg, taskLock)

	llmFactory := o.llmFactory
	if llmFactory == nil {
		llmFactory = llm.NewService
	}
	chatDeps := api.ChatDeps{
		Retrieval:   retrieval,
		QA:          qaSvc,
		Attachments: attSvc,
		LLMFactory:  llmFactory,
	}
	kbDeps := api.KBDeps{
		KB:             kbSvc,
		DocProc:        docProc,
		URLs:           urlSvc,
		QA:             qaSvc,
		Crawler:        cr,
		RunAsync:       o.runAsync,
		ProbeEmbedding: o.probeEmbedding,
	}

	effectiveStaticDir := o.staticDir
	if effectiveStaticDir == "" {
		effectiveStaticDir = os.Getenv("STATIC_DIR")
	}
	readStaticWithType := func(name string) ([]byte, string, bool) {
		if o.staticFS != nil {
			data, err := fs.ReadFile(o.staticFS, name)
			if err != nil {
				return nil, "", false
			}
			return data, assetContentType(name), true
		}
		data, contentType, err := web.ReadStaticAsset(name, effectiveStaticDir)
		if err != nil {
			return nil, "", false
		}
		return data, contentType, true
	}

	hooks := api.Hooks{
		OnDeleteExampleAgent: func(ctx context.Context, tx *sql.Tx, agent *models.Agent) error {
			if exampleSeeder.IsExampleAgent(ctx, tx, agent) {
				return exampleSeeder.MarkExampleSeedDeclined(ctx, tx, agent.WorkspaceID)
			}
			return nil
		},
		OnRemoveAttachmentFiles: func(sessionDBIDs []string) int {
			return kb.RemoveAttachmentFiles(cfg.ChatAttachmentsRoot, sessionDBIDs)
		},
		WidgetSDKBytes: func() ([]byte, error) {
			if o.staticFS != nil {
				return fs.ReadFile(o.staticFS, "sdk.js")
			}
			data, _, err := web.ReadStaticAsset("sdk.js", effectiveStaticDir)
			return data, err
		},
		StaticAsset: readStaticWithType,
		RegisterExtraRoutes: func(s *api.Server, mux *http.ServeMux) {
			s.TaskLock = taskLock
			api.RegisterChatRoutes(s, mux, chatDeps)
			api.RegisterKBAndQARoutes(s, mux, kbDeps)
		},
	}
	if !o.disableExampleSeed {
		hooks.OnExampleSeed = func(ctx context.Context, workspaceID int64) {
			exampleSeeder.EnsureExampleAgent(ctx, workspaceID)
		}
	}

	apiServer := api.NewServer(sqlDB, cfg, enc, hub, hooks)

	webOpts := make([]web.Option, 0, 4)
	if o.spaFS != nil {
		webOpts = append(webOpts, web.WithSPAFS(o.spaFS))
	}
	if o.staticFS != nil {
		webOpts = append(webOpts, web.WithStaticFS(o.staticFS))
	}
	if o.frontendDir != "" {
		webOpts = append(webOpts, web.WithFrontendDir(o.frontendDir))
	}
	if o.staticDir != "" {
		webOpts = append(webOpts, web.WithStaticDir(o.staticDir))
	}
	handler := web.NewHandler(apiServer.Handler(), cfg, webOpts...)

	sched := scheduler.NewManager(scheduler.Deps{
		DB:         sqlDB,
		Cfg:        cfg,
		Enc:        enc,
		Hub:        hub,
		KBService:  kbSvc,
		URLService: urlSvc,
		DocProc:    docProc,
		TaskLock:   taskLock,
		UploadRoot: cfg.ChatAttachmentsRoot,
	})

	app := &App{
		Cfg:               cfg,
		DB:                sqlDB,
		Handler:           handler,
		Scheduler:         sched,
		Hub:               hub,
		Enc:               enc,
		Vector:            vec,
		TaskLock:          taskLock,
		Crawler:           cr,
		KBService:         kbSvc,
		DocProcessor:      docProc,
		Retrieval:         retrieval,
		QA:                qaSvc,
		URLService:        urlSvc,
		Attachments:       attSvc,
		ExampleSeeder:     exampleSeeder,
		APIServer:         apiServer,
		disableSchedulers: o.disableSchedulers,
	}
	cleanup = false
	return app, nil
}

func prepareAppDirectories(cfg *config.Config) error {
	paths := []struct {
		label string
		path  string
	}{
		{"data directory", cfg.DataDir},
		{"uploads root", cfg.UploadsRoot},
		{"chat attachments root", cfg.ChatAttachmentsRoot},
	}
	for _, item := range paths {
		path := strings.TrimSpace(item.path)
		if path == "" || path == ":memory:" {
			continue
		}
		if err := os.MkdirAll(path, 0o755); err != nil {
			return fmt.Errorf("create %s %s: %w", item.label, path, err)
		}
	}
	sqlitePath := strings.TrimSpace(cfg.SQLitePath())
	if sqlitePath != "" && sqlitePath != ":memory:" && !strings.HasPrefix(sqlitePath, "file::memory:") {
		if err := os.MkdirAll(filepath.Dir(sqlitePath), 0o755); err != nil {
			return fmt.Errorf("create sqlite directory: %w", err)
		}
	}
	return nil
}

// Start launches the background schedulers unless running in test mode or
// schedulers were explicitly disabled.
func (a *App) Start(ctx context.Context) {
	if a == nil || a.Scheduler == nil || a.disableSchedulers {
		return
	}
	if a.Cfg != nil && a.Cfg.IsTestMode() {
		return
	}
	a.Scheduler.Start(ctx)
}

// Close stops the schedulers (bounded when ctx has no deadline) and closes the
// database.
func (a *App) Close(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	if a.Scheduler != nil {
		a.Scheduler.Stop(ctx)
	}
	if a.DB != nil {
		return a.DB.Close()
	}
	return nil
}

func assetContentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json", ".map":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".xml":
		return "application/xml"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	if contentType := mime.TypeByExtension(ext); contentType != "" {
		return contentType
	}
	return "application/octet-stream"
}
