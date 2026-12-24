package kb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/docparse"
	"github.com/haoyiyin/basjoo/internal/models"
)

const (
	ExampleAgentName = "Basjoo 助手"
	ExampleKBName    = "Basjoo 项目知识库"
	ExampleURL       = "https://github.com/haoyiyin/basjoo"

	SeedPending  = "pending"
	SeedSeeded   = "seeded"
	SeedDeclined = "declined"

	exampleProbeText = "basjoo-example-seed-probe"
	exampleModel     = "ibm-granite/granite-embedding-97m-multilingual-r2"

	ExampleAgentDescription = "示例智能体：已绑定 Basjoo 项目知识库，但出厂未配置 LLM 密钥，需先在 设置 → AI 配置 中配置密钥才能对话。"

	ExampleSystemPrompt = "你是 Basjoo 助手，负责介绍并演示 Basjoo 这个开源 AI 智能客服平台。\n\n" +
		"注意：这个示例智能体出厂时没有配置任何 LLM 密钥，在管理员到 设置 → AI 配置 配置好密钥之前，对话无法进行（接口会直接报错 API_KEY_MISSING）。请提醒对方先去配置密钥。\n\n" +
		"Basjoo 的能力主要包括：\n" +
		"1. RAG 知识库：把网页和文档抓取、切块、向量化后存入向量库，回答时先检索再生成；\n" +
		"2. 多 provider 的智能体：可配置 OpenAI 兼容接口、Anthropic、DeepSeek、Gemini、通义、Kimi、硅基流动等模型服务商；\n" +
		"3. 可嵌入的聊天组件：把客服窗口嵌入到任意网站，并支持来源展示、人工接管、会话管理。\n\n" +
		"回答规则：\n" +
		"- 只回答与 Basjoo 本项目相关的问题（功能、部署、配置、知识库、聊天组件、接口用法等）；\n" +
		"- 优先依据绑定的知识库内容作答，知识库来源是项目主页 " + ExampleURL + "；\n" +
		"- 知识库里查不到、或者你不确定的内容，直接说不知道，不要编造功能、版本号、价格或性能数字，并建议对方到项目主页查看或提 issue；\n" +
		"- 与 Basjoo 无关的问题，礼貌说明你只了解 Basjoo 这个项目；\n" +
		"- 用与提问者相同的语言回答，简洁清楚。"
)

// ExampleSeeder creates the built-in example KB/agent/URL for a new workspace.
type ExampleSeeder struct {
	sqlDB  *sql.DB
	kbSvc  *KBService
	urlSvc *URLService
	cfg    *config.Config
	lock   *crawler.TaskLock

	// ProbeFn measures the local embedding provider's vector width. When nil,
	// the 3-second local probe is used.
	ProbeFn func(ctx context.Context) (int, error)
}

// NewExampleSeeder builds an ExampleSeeder.
func NewExampleSeeder(sqlDB *sql.DB, kbSvc *KBService, urlSvc *URLService, cfg *config.Config, lock *crawler.TaskLock) *ExampleSeeder {
	if lock == nil {
		lock = crawler.DefaultTaskLock
	}
	s := &ExampleSeeder{
		sqlDB:  sqlDB,
		kbSvc:  kbSvc,
		urlSvc: urlSvc,
		cfg:    cfg,
		lock:   lock,
	}
	s.ProbeFn = s.defaultProbe
	return s
}

func (s *ExampleSeeder) defaultProbe(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	baseURL := ""
	model := exampleModel
	if s.cfg != nil {
		baseURL = strings.TrimSpace(s.cfg.LocalEmbeddingBaseURL)
		if strings.TrimSpace(s.cfg.LocalEmbeddingModel) != "" {
			model = s.cfg.LocalEmbeddingModel
		}
	}
	if baseURL == "" {
		baseURL = docparse.DefaultEmbeddingBaseURL("local", "")
	}
	vectors, err := docparse.EmbedTexts(probeCtx, []string{exampleProbeText}, model, baseURL, "")
	if err != nil {
		return 0, err
	}
	if len(vectors) == 0 || len(vectors[0]) == 0 {
		return 0, errors.New("local embedding probe returned no vectors")
	}
	return len(vectors[0]), nil
}

func (s *ExampleSeeder) probeLocal(ctx context.Context) (dimension int, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			dimension = 0
			err = fmt.Errorf("probe panicked: %v", recovered)
		}
	}()
	probe := s.ProbeFn
	if probe == nil {
		probe = s.defaultProbe
	}
	return probe(ctx)
}

func (s *ExampleSeeder) discardOrphanKB(ctx context.Context, kbID string) {
	if strings.TrimSpace(kbID) == "" {
		return
	}
	if s.kbSvc != nil && s.kbSvc.vec != nil {
		_ = s.kbSvc.vec.DeleteCollection(ctx, kbID)
		_ = s.kbSvc.vec.DeleteQACollection(ctx, kbID)
	}
	_, _ = s.sqlDB.ExecContext(ctx, `DELETE FROM knowledge_bases WHERE id = ?`, kbID)
}

func newAgentID() string {
	hex := strings.ReplaceAll(uuid.NewString(), "-", "")
	if len(hex) > 12 {
		hex = hex[:12]
	}
	return "agt_" + hex
}

func (s *ExampleSeeder) finishSeed(ctx context.Context, workspaceID int64, kbID string) (int64, error) {
	agentID := newAgentID()
	var urlID int64
	err := db.WithTx(ctx, s.sqlDB, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO agents (
				id, workspace_id, name, description, system_prompt, model,
				provider_type, api_key, api_base, kb_id, created_at
			) VALUES (?, ?, ?, ?, ?, '', 'openai', '', '', ?, ?)`,
			agentID, workspaceID, ExampleAgentName, ExampleAgentDescription,
			ExampleSystemPrompt, kbID, now,
		); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx,
			`INSERT INTO url_sources (kb_id, url, normalized_url, status, created_at, updated_at)
			 VALUES (?, ?, ?, 'pending', ?, ?)`,
			kbID, ExampleURL, models.NormalizeURL(ExampleURL), now, now,
		)
		if err != nil {
			return err
		}
		urlID, err = result.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE workspaces SET example_seed_state = ? WHERE id = ?`,
			SeedSeeded, workspaceID,
		)
		return err
	})
	return urlID, err
}

func (s *ExampleSeeder) markFetchFailure(urlID int64, message string) {
	runes := []rune(message)
	if len(runes) > 500 {
		message = string(runes[:500])
	}
	ctx := context.Background()
	_, _ = s.sqlDB.ExecContext(ctx,
		`UPDATE url_sources SET status = 'failed', last_error = ?, updated_at = ?
		 WHERE id = ? AND status IN ('pending', 'fetching')`,
		message, time.Now().UTC(), urlID,
	)
}

func (s *ExampleSeeder) queueExampleFetch(kbID string, urlID int64) {
	if s.urlSvc == nil || s.lock == nil {
		return
	}
	hex := strings.ReplaceAll(uuid.NewString(), "-", "")
	if len(hex) > 8 {
		hex = hex[:8]
	}
	jobID := "refetch_" + kbID + "_" + hex
	acquired, errReason := s.lock.AcquireTask(kbID, crawler.TaskTypeURLRefetch, jobID)
	if !acquired {
		log.Printf("Example fetch for KB %s left pending (lock held: %s)", kbID, errReason)
		return
	}
	urlSvc := s.urlSvc
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				s.markFetchFailure(urlID, fmt.Sprintf("example fetch panicked: %v", recovered))
			}
			if s.lock != nil {
				_ = s.lock.ReleaseTask(kbID, jobID)
			}
		}()
		err := urlSvc.ProcessURLRefetch(context.Background(), URLRefetchParams{
			KBID:        kbID,
			URLIDs:      []int64{urlID},
			Force:       false,
			JobID:       jobID,
			ReleaseLock: true,
		})
		if err != nil {
			s.markFetchFailure(urlID, err.Error())
		}
	}()
}

// EnsureExampleAgent seeds the example KB, agent and pending URL source for one
// workspace. It is idempotent and exception-safe: failures leave the state
// pending (retry on next login) and never propagate.
func (s *ExampleSeeder) EnsureExampleAgent(ctx context.Context, workspaceID int64) {
	if workspaceID == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("Example seed failed for workspace %d: %v", workspaceID, recovered)
		}
	}()
	if s.sqlDB == nil {
		return
	}
	var state sql.NullString
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT example_seed_state FROM workspaces WHERE id = ?`, workspaceID,
	).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		log.Printf("Example seed state read failed for workspace %d: %v", workspaceID, err)
		return
	}
	if !state.Valid || state.String != SeedPending {
		return
	}
	var existingID string
	err = s.sqlDB.QueryRowContext(ctx,
		`SELECT id FROM knowledge_bases WHERE workspace_id = ? AND name = ? LIMIT 1`,
		workspaceID, ExampleKBName,
	).Scan(&existingID)
	if err == nil {
		_, _ = s.sqlDB.ExecContext(ctx,
			`UPDATE workspaces SET example_seed_state = ? WHERE id = ?`,
			SeedSeeded, workspaceID,
		)
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		log.Printf("Example KB lookup failed for workspace %d: %v", workspaceID, err)
		return
	}
	dimension, probeErr := s.probeLocal(ctx)
	if probeErr != nil || dimension <= 0 {
		log.Printf("Local embedding provider unavailable; example seed stays pending for workspace %d: %v", workspaceID, probeErr)
		return
	}
	kbSvc := s.kbSvc
	if kbSvc == nil {
		kbSvc = NewKBService(s.sqlDB, nil, s.cfg, nil, s.lock)
	}
	baseURL := ""
	model := exampleModel
	if s.cfg != nil {
		baseURL = strings.TrimSpace(s.cfg.LocalEmbeddingBaseURL)
		if strings.TrimSpace(s.cfg.LocalEmbeddingModel) != "" {
			model = s.cfg.LocalEmbeddingModel
		}
	}
	if baseURL == "" {
		baseURL = docparse.DefaultEmbeddingBaseURL("local", "")
	}
	kb, err := kbSvc.CreateKnowledgeBase(ctx, CreateKBParams{
		WorkspaceID:        workspaceID,
		Name:               ExampleKBName,
		EmbeddingProvider:  "local",
		EmbeddingModel:     model,
		EmbeddingBaseURL:   &baseURL,
		EmbeddingAPIKey:    nil,
		EmbeddingDimension: dimension,
	})
	if err != nil || kb == nil {
		log.Printf("Example KB creation failed for workspace %d: %v", workspaceID, err)
		return
	}
	createdKBID := kb.ID
	urlID, err := s.finishSeed(ctx, workspaceID, createdKBID)
	if err != nil {
		log.Printf("Example seed failed for workspace %d: %v", workspaceID, err)
		s.discardOrphanKB(ctx, createdKBID)
		return
	}
	if s.cfg != nil && s.cfg.IsTestMode() {
		return
	}
	if s.urlSvc == nil {
		return
	}
	s.queueExampleFetch(createdKBID, urlID)
}

// IsExampleAgent reports whether an agent is the built-in example, by name or
// by the KB it points at.
func IsExampleAgent(ctx context.Context, exec interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, agent *models.Agent) bool {
	if agent == nil {
		return false
	}
	if agent.Name == ExampleAgentName {
		return true
	}
	if agent.KBID == nil || *agent.KBID == "" {
		return false
	}
	if exec == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var name sql.NullString
	if err := exec.QueryRowContext(ctx,
		`SELECT name FROM knowledge_bases WHERE id = ?`, *agent.KBID,
	).Scan(&name); err != nil {
		return false
	}
	return name.Valid && name.String == ExampleKBName
}

// MarkExampleSeedDeclined records that the operator removed the example, so a
// later login does not recreate it. It mutates the caller's transaction.
func MarkExampleSeedDeclined(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, workspaceID int64) error {
	if workspaceID == 0 {
		return nil
	}
	if exec == nil {
		return errors.New("nil executor")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := exec.ExecContext(ctx,
		`UPDATE workspaces SET example_seed_state = ? WHERE id = ?`,
		SeedDeclined, workspaceID,
	)
	return err
}

// IsExampleAgent is the receiver form of the package-level helper.
func (s *ExampleSeeder) IsExampleAgent(ctx context.Context, exec interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, agent *models.Agent) bool {
	return IsExampleAgent(ctx, exec, agent)
}

// MarkExampleSeedDeclined is the receiver form of the package-level helper.
func (s *ExampleSeeder) MarkExampleSeedDeclined(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, workspaceID int64) error {
	return MarkExampleSeedDeclined(ctx, exec, workspaceID)
}
