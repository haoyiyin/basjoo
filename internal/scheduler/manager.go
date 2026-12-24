// Package scheduler ports Basjoo's background schedulers from
// backend/services/scheduler.py to Go.
package scheduler

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/ws"
)

// Default intervals and thresholds mirror backend/services/scheduler.py.
const (
	DefaultURLFetchInterval         = time.Hour
	DefaultHistoryCleanupInterval   = 24 * time.Hour
	DefaultSessionAutoCloseInterval = 5 * time.Minute
	DefaultAgentPurgeInterval       = 24 * time.Hour
	DefaultWebhookInterval          = 30 * time.Second
	DefaultDocumentProcessing       = 15 * time.Second
	DefaultOutcomeClassifier        = 5 * time.Minute

	DefaultInactivityTimeout = 30 * time.Minute
	DefaultDocumentBatchSize = 10
	DefaultOutcomeBatchSize  = 50
	DefaultPurgeGracePeriod  = 7 * 24 * time.Hour
)

// Deps bundles the dependencies shared by every scheduler.
type Deps struct {
	DB         *sql.DB
	Cfg        *config.Config
	Enc        *crypto.Encryptor
	Hub        *ws.Hub
	KBService  *kb.KBService
	URLService *kb.URLService
	DocProc    *kb.DocumentProcessor
	TaskLock   *crawler.TaskLock
	HTTPClient *http.Client // optional override for webhook delivery tests
	UploadRoot string       // optional override for attachment cleanup tests
	Now        func() time.Time
}

func (d Deps) normalized() Deps {
	if d.Cfg == nil {
		d.Cfg = &config.Config{}
	}
	if d.TaskLock == nil {
		d.TaskLock = crawler.DefaultTaskLock
	}
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	return d
}

// Manager owns all seven background schedulers and their lifecycle.
type Manager struct {
	URLFetch          *URLFetchScheduler
	HistoryCleanup    *HistoryCleanupScheduler
	SessionAutoClose  *SessionAutoCloseScheduler
	AgentPurge        *AgentPurgeScheduler
	WebhookDelivery   *WebhookDeliveryScheduler
	DocProcessing     *DocumentProcessingScheduler
	OutcomeClassifier *OutcomeClassifierScheduler

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	wg      *sync.WaitGroup
}

// NewManager constructs a Manager and every scheduler from deps.
func NewManager(deps Deps) *Manager {
	d := deps.normalized()
	return &Manager{
		URLFetch:          NewURLFetchScheduler(d),
		HistoryCleanup:    NewHistoryCleanupScheduler(d),
		SessionAutoClose:  NewSessionAutoCloseScheduler(d),
		AgentPurge:        NewAgentPurgeScheduler(d),
		WebhookDelivery:   NewWebhookDeliveryScheduler(d),
		DocProcessing:     NewDocumentProcessingScheduler(d),
		OutcomeClassifier: NewOutcomeClassifierScheduler(d),
	}
}

// Start starts every scheduler. Calling Start while the manager is already
// running is a safe no-op.
func (m *Manager) Start(ctx context.Context) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		log.Printf("[scheduler] manager already running")
		return
	}

	runCtx, cancel := context.WithCancel(ctx)
	wg := &sync.WaitGroup{}
	m.running = true
	m.cancel = cancel
	m.wg = wg

	// Match backend/main.py: purge expired agents once before its interval loop
	// starts. A panic in one scheduler must never take down the process.
	if m.AgentPurge != nil && runCtx.Err() == nil {
		safeRun("agent_purge(initial)", func() {
			if _, err := m.AgentPurge.PurgeExpiredAgents(runCtx); err != nil {
				log.Printf("[scheduler] agent_purge(initial) failed: %v", err)
			}
		})
	}

	start := func(run func(context.Context)) {
		if run == nil {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			run(runCtx)
		}()
	}
	start(m.URLFetch.run)
	start(m.HistoryCleanup.run)
	start(m.SessionAutoClose.run)
	start(m.AgentPurge.run)
	start(m.WebhookDelivery.run)
	start(m.DocProcessing.run)
	start(m.OutcomeClassifier.run)
}

// Stop cancels every scheduler loop and waits for active ticks to finish,
// bounded by ctx.
func (m *Manager) Stop(ctx context.Context) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return
	}
	cancel := m.cancel
	wg := m.wg
	m.running = false
	m.cancel = nil
	m.wg = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if wg == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		log.Printf("[scheduler] stop timed out: %v", ctx.Err())
	}
}

// safeRun executes fn, recovering and logging any panic.
func safeRun(name string, fn func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("[scheduler] %s panicked: %v\n%s", name, recovered, debug.Stack())
		}
	}()
	fn()
}

// runPeriodic runs tick on a fixed interval until ctx is cancelled. Ticks are
// executed synchronously inside this goroutine, so two ticks of the same
// scheduler can never overlap. Panics are contained per tick.
//
// When immediate is true the first tick runs right away. Otherwise the first
// tick runs after initialDelay (or the interval when initialDelay is zero),
// matching APScheduler's interval trigger default.
func runPeriodic(
	ctx context.Context,
	name string,
	interval time.Duration,
	initialDelay time.Duration,
	immediate bool,
	tick func(context.Context),
) {
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = time.Hour
	}
	if tick == nil {
		return
	}

	run := func() {
		if ctx.Err() != nil {
			return
		}
		safeRun(name, func() { tick(ctx) })
	}

	if immediate {
		run()
		if ctx.Err() != nil {
			return
		}
	} else {
		delay := interval
		if initialDelay > 0 {
			delay = initialDelay
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		run()
		if ctx.Err() != nil {
			return
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

func nowUTC(fn func() time.Time) time.Time {
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}

func formatSQLTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.999999")
}

func attachmentRoot(cfg *config.Config, override string) string {
	if override != "" {
		return override
	}
	if cfg != nil && cfg.ChatAttachmentsRoot != "" {
		return cfg.ChatAttachmentsRoot
	}
	return ""
}
