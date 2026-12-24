package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crypto"
)

const defaultSimilarityThreshold = 0.01

// RunMigrations applies the idempotent schema upgrades from
// backend/sqlite_migrations.py and ensures every current table/index exists.
func RunMigrations(ctx context.Context, db *sql.DB) error {
	return WithTx(ctx, db, func(tx *sql.Tx) error {
		return runMigrationsTx(ctx, tx)
	})
}

func runMigrationsTx(ctx context.Context, tx *sql.Tx) error {
	agentsExists, err := tableExists(ctx, tx, "agents")
	if err != nil {
		return err
	}
	if agentsExists {
		if err := migrateAgents(ctx, tx); err != nil {
			return err
		}
		if err := backfillAgents(ctx, tx); err != nil {
			return err
		}
	}
	if err := dropRetiredAgentColumns(ctx, tx); err != nil {
		return err
	}
	if err := dropRetiredAgentOptionColumns(ctx, tx); err != nil {
		return err
	}
	if err := dropRetiredQuotaColumns(ctx, tx); err != nil {
		return err
	}

	workspacesExists, err := tableExists(ctx, tx, "workspaces")
	if err != nil {
		return err
	}
	if workspacesExists {
		if err := migrateWorkspaces(ctx, tx); err != nil {
			return err
		}
	}

	if err := migrateKnowledgeBases(ctx, tx); err != nil {
		return err
	}
	if err := migrateURLSources(ctx, tx); err != nil {
		return err
	}

	adminExists, _ := tableExists(ctx, tx, "admin_users")
	if adminExists {
		if err := migrateAdminUsers(ctx, tx); err != nil {
			return err
		}
	}

	sessionsExists, _ := tableExists(ctx, tx, "chat_sessions")
	if sessionsExists {
		if err := migrateChatSessions(ctx, tx); err != nil {
			return err
		}
	}
	messagesExists, _ := tableExists(ctx, tx, "chat_messages")
	if messagesExists {
		if err := migrateChatMessages(ctx, tx); err != nil {
			return err
		}
		if err := dropRetiredChatMessageColumns(ctx, tx); err != nil {
			return err
		}
	}
	quotasExists, _ := tableExists(ctx, tx, "workspace_quotas")
	if quotasExists {
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_quotas SET max_agents = 10 WHERE max_agents IS NULL OR max_agents < 10"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workspace_quotas SET max_urls = 500 WHERE max_urls = 50"); err != nil {
			return err
		}
	}
	leadsExists, _ := tableExists(ctx, tx, "leads")
	if leadsExists {
		if err := ensureColumns(ctx, tx, "leads", [][2]string{
			{"page_url", "VARCHAR(1000)"},
			{"contacted", "BOOLEAN DEFAULT 0"},
			{"contacted_at", "DATETIME"},
			{"updated_at", "DATETIME"},
		}); err != nil {
			return err
		}
		_, _ = tx.ExecContext(ctx, "UPDATE leads SET contacted = 0 WHERE contacted IS NULL")
	}
	qaExists, _ := tableExists(ctx, tx, "qa_items")
	if qaExists {
		if err := ensureColumns(ctx, tx, "qa_items", [][2]string{{"keywords", "TEXT"}}); err != nil {
			return err
		}
	}

	// Deduplicate before createSchemaExec creates the unique indexes.
	if err := dedupeAgentsKBID(ctx, tx); err != nil {
		return err
	}
	if err := dedupeActiveChatSessions(ctx, tx); err != nil {
		return err
	}
	if err := dedupeURLSources(ctx, tx); err != nil {
		return err
	}
	if err := dedupeQAItems(ctx, tx); err != nil {
		return err
	}
	if err := dedupeAgentMembers(ctx, tx); err != nil {
		return err
	}
	if err := dedupeWorkspaceQuotas(ctx, tx); err != nil {
		return err
	}

	// Create every missing table/index and re-assert index DDL.
	if err := createSchemaExec(ctx, tx); err != nil {
		return err
	}

	// Ensure partial unique indexes exist even if schema creation did not see
	// the table (e.g. an unusual legacy shape).
	ensureIndexStatements := []string{
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_agents_kb_id ON agents(kb_id) WHERE kb_id IS NOT NULL",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_chat_sessions_active_session ON chat_sessions(agent_id, session_id) WHERE status != 'closed'",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_kb_normalized_url ON url_sources(kb_id, normalized_url)",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_qa_items_kb_question ON qa_items(kb_id, question)",
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_agent_member_admin ON agent_members(agent_id, admin_user_id)",
	}
	for _, statement := range ensureIndexStatements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func tableExists(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var name string
	err := tx.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func tableColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	result := make(map[string]bool)
	for rows.Next() {
		values := make([]any, len(cols))
		pointers := make([]any, len(cols))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		if len(values) > 1 {
			if name, ok := values[1].(string); ok {
				result[name] = true
			} else if bytes, ok := values[1].([]byte); ok {
				result[string(bytes)] = true
			}
		}
	}
	return result, rows.Err()
}

func ensureColumns(ctx context.Context, tx *sql.Tx, table string, columns [][2]string) error {
	exists, err := tableExists(ctx, tx, table)
	if err != nil || !exists {
		return err
	}
	existing, err := tableColumns(ctx, tx, table)
	if err != nil {
		return err
	}
	for _, column := range columns {
		if existing[column[0]] {
			continue
		}
		statement := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column[0], column[1])
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("add %s.%s: %w", table, column[0], err)
		}
	}
	return nil
}

// ---- agents ----------------------------------------------------------------

func migrateAgents(ctx context.Context, tx *sql.Tx) error {
	existing, err := tableColumns(ctx, tx, "agents")
	if err != nil {
		return err
	}
	if existing["rate_limit_per_hour"] && !existing["rate_limit_per_minute"] {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE agents RENAME COLUMN rate_limit_per_hour TO rate_limit_per_minute"); err != nil {
			return err
		}
	}

	columns := [][2]string{
		{"avatar", "VARCHAR(500)"},
		{"deleted_at", "DATETIME"},
		{"purge_after", "DATETIME"},
		{"provider_type", "VARCHAR(50)"},
		{"azure_endpoint", "VARCHAR(500)"},
		{"azure_deployment_name", "VARCHAR(100)"},
		{"azure_api_version", "VARCHAR(20)"},
		{"anthropic_version", "VARCHAR(20) DEFAULT '2023-06-01'"},
		{"google_project_id", "VARCHAR(100)"},
		{"google_region", "VARCHAR(50)"},
		{"provider_config", "TEXT"},
		{"jina_api_key", "VARCHAR(500)"},
		{"siliconflow_api_key", "VARCHAR(500) DEFAULT ''"},
		{"embedding_provider", "VARCHAR(20)"},
		{"embedding_api_base", "VARCHAR(500)"},
		{"embedding_model", "VARCHAR(100) DEFAULT 'jina-embeddings-v3'"},
		{"embedding_batch_size", "INTEGER DEFAULT 4"},
		{"kb_setup_completed", "BOOLEAN DEFAULT 0"},
		{"kb_id", "VARCHAR(36)"},
		{"crawl_max_depth", "INTEGER DEFAULT 2"},
		{"crawl_max_pages", "INTEGER DEFAULT 500"},
		{"url_fetch_interval_days", "INTEGER DEFAULT 7"},
		{"enable_auto_fetch", "BOOLEAN DEFAULT 0"},
		{"top_k", "INTEGER DEFAULT 5"},
		{"similarity_threshold", fmt.Sprintf("FLOAT DEFAULT %v", defaultSimilarityThreshold)},
		{"enable_context", "BOOLEAN DEFAULT 0"},
		{"rate_limit_per_minute", "INTEGER DEFAULT 20"},
		{"restricted_reply", "TEXT DEFAULT '抱歉，当前服务受限，请稍后再试。'"},
		{"last_error_code", "VARCHAR(50)"},
		{"last_error_message", "TEXT"},
		{"last_error_at", "DATETIME"},
		{"allowed_widget_origins", "TEXT"},
		{"persona_type", "VARCHAR(20) DEFAULT 'general'"},
		{"widget_title", "VARCHAR(100) DEFAULT 'AI 客服'"},
		{"widget_color", "VARCHAR(20) DEFAULT '#F9CA02'"},
		{"welcome_message", "TEXT DEFAULT '您好！我是Basjoo助手，有什么可以帮您的吗？'"},
		{"history_days", "INTEGER DEFAULT 30"},
		{"excluded_paths", "TEXT"},
		{"display_mode", "VARCHAR(20) DEFAULT 'bubble'"},
		{"inline_container", "VARCHAR(200)"},
		{"starters", "TEXT"},
		{"widget_cards", "TEXT"},
		{"traffic_percentage", "INTEGER DEFAULT 100"},
		{"business_hours", "TEXT"},
		{"away_message", "TEXT"},
		{"ai_disclosure", "TEXT"},
		{"prechat_mode", "VARCHAR(20) DEFAULT 'off'"},
		{"fixed_facts", "TEXT"},
		{"fallback_mode", "VARCHAR(20) DEFAULT 'off'"},
		{"identity_secret", "VARCHAR(500)"},
		{"webhook_url", "VARCHAR(1000)"},
		{"webhook_secret", "VARCHAR(500)"},
		{"is_active", "BOOLEAN DEFAULT 1"},
		{"created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
		{"updated_at", "DATETIME"},
	}
	if err := ensureColumns(ctx, tx, "agents", columns); err != nil {
		return err
	}

	// Normalisations matching _migrate_agents.
	normalisations := []string{
		"UPDATE agents SET widget_color = '#F9CA02' WHERE LOWER(widget_color) IN ('#06b6d4', '#00aaff')",
		"UPDATE agents SET display_mode = 'bubble' WHERE display_mode IS NULL OR display_mode = ''",
		"UPDATE agents SET traffic_percentage = 100 WHERE traffic_percentage IS NULL",
		"UPDATE agents SET prechat_mode = 'off' WHERE prechat_mode IS NULL OR prechat_mode = ''",
		"UPDATE agents SET fallback_mode = 'off' WHERE fallback_mode IS NULL OR fallback_mode = ''",
		"UPDATE agents SET fallback_mode = 'off' WHERE fallback_mode IN ('llm', 'llm_then_keyword')",
	}
	for _, statement := range normalisations {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func backfillAgents(ctx context.Context, tx *sql.Tx) error {
	columns, err := tableColumns(ctx, tx, "agents")
	if err != nil {
		return err
	}
	if columns["provider_type"] {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agents SET provider_type = NULL
			WHERE provider_type IS NOT NULL AND provider_type NOT IN
			('openai','openai_native','google','anthropic','xai','openrouter','zai','deepseek','volcengine','moonshot','aliyun_bailian','siliconflow','tencentcloud')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE agents SET provider_type = CASE
				WHEN api_base LIKE '%deepseek%' OR model LIKE 'deepseek%' THEN 'deepseek'
				WHEN api_base LIKE '%siliconflow%' THEN 'siliconflow'
				WHEN api_base LIKE '%google%' OR api_base LIKE '%gemini%' THEN 'google'
				WHEN api_base LIKE '%anthropic%' OR api_base LIKE '%claude%' THEN 'anthropic'
				WHEN api_base LIKE '%x.ai%' OR api_base LIKE '%xai%' THEN 'xai'
				WHEN api_base LIKE '%openai%' OR api_base LIKE '%azure%' THEN 'openai'
				ELSE 'openai' END
			WHERE provider_type IS NULL OR provider_type = ''`); err != nil {
			return err
		}
	}
	if columns["embedding_provider"] {
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET embedding_provider = NULL WHERE embedding_provider NOT IN ('jina', 'siliconflow', 'custom')"); err != nil {
			return err
		}
		if columns["provider_type"] {
			if _, err := tx.ExecContext(ctx, "UPDATE agents SET embedding_provider = 'siliconflow' WHERE provider_type = 'siliconflow' AND (embedding_provider IS NULL OR embedding_provider = '')"); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET embedding_provider = 'jina' WHERE embedding_provider IS NULL OR embedding_provider = ''"); err != nil {
			return err
		}
	}
	if columns["embedding_model"] {
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET embedding_model = 'jina-embeddings-v3' WHERE embedding_model IS NULL OR embedding_model = ''"); err != nil {
			return err
		}
	}
	if columns["persona_type"] {
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET persona_type = 'general' WHERE persona_type IS NULL OR persona_type = ''"); err != nil {
			return err
		}
	}
	if columns["top_k"] {
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET top_k = 5 WHERE top_k IS NULL"); err != nil {
			return err
		}
	}
	if columns["similarity_threshold"] {
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET similarity_threshold = ? WHERE similarity_threshold IS NULL OR similarity_threshold = 0.3", defaultSimilarityThreshold); err != nil {
			return err
		}
	}
	if columns["rate_limit_per_minute"] {
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET rate_limit_per_minute = 20 WHERE rate_limit_per_minute IS NULL"); err != nil {
			return err
		}
	}
	if columns["history_days"] {
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET history_days = 30 WHERE history_days IS NULL"); err != nil {
			return err
		}
	}
	for _, flagCol := range []string{"enable_auto_fetch", "enable_context"} {
		if columns[flagCol] {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("UPDATE agents SET %s = 0 WHERE %s IS NULL", flagCol, flagCol)); err != nil {
				return err
			}
		}
	}
	if columns["crawl_max_depth"] {
		_, _ = tx.ExecContext(ctx, "UPDATE agents SET crawl_max_depth = 2 WHERE crawl_max_depth IS NULL")
	}
	if columns["crawl_max_pages"] {
		_, _ = tx.ExecContext(ctx, "UPDATE agents SET crawl_max_pages = 500 WHERE crawl_max_pages IS NULL")
	}
	if columns["url_fetch_interval_days"] {
		_, _ = tx.ExecContext(ctx, "UPDATE agents SET url_fetch_interval_days = 7 WHERE url_fetch_interval_days IS NULL")
	}
	if columns["widget_title"] {
		_, _ = tx.ExecContext(ctx, "UPDATE agents SET widget_title = 'AI 客服' WHERE widget_title IS NULL OR widget_title = ''")
	}
	if columns["widget_color"] {
		_, _ = tx.ExecContext(ctx, "UPDATE agents SET widget_color = '#F9CA02' WHERE widget_color IS NULL OR widget_color = ''")
		_, _ = tx.ExecContext(ctx, "UPDATE agents SET widget_color = '#F9CA02' WHERE widget_color IN ('#06B6D4', '#00aaff')")
	}
	if columns["welcome_message"] {
		_, _ = tx.ExecContext(ctx, "UPDATE agents SET welcome_message = '您好！我是Basjoo助手，有什么可以帮您的吗？' WHERE welcome_message IS NULL OR welcome_message = ''")
	}
	if columns["restricted_reply"] {
		_, _ = tx.ExecContext(ctx, "UPDATE agents SET restricted_reply = ? WHERE restricted_reply IS NULL OR restricted_reply = ''", "抱歉，当前服务受限，请稍后再试。")
	}
	return nil
}

// ---- workspaces ------------------------------------------------------------

func migrateWorkspaces(ctx context.Context, tx *sql.Tx) error {
	if err := ensureColumns(ctx, tx, "workspaces", [][2]string{
		{"example_seed_state", "VARCHAR(20) NOT NULL DEFAULT 'pending'"},
	}); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE workspaces SET example_seed_state = 'pending' WHERE example_seed_state IS NULL OR example_seed_state = ''")
	return err
}

// ---- knowledge bases -------------------------------------------------------

func migrateKnowledgeBases(ctx context.Context, tx *sql.Tx) error {
	exists, err := tableExists(ctx, tx, "knowledge_bases")
	if err != nil || !exists {
		return err
	}
	if err := ensureColumns(ctx, tx, "knowledge_bases", [][2]string{
		{"workspace_id", "INTEGER"},
		{"embedding_provider", "TEXT DEFAULT 'jina'"},
		{"embedding_api_key", "TEXT"},
		{"embedding_batch_size", "INTEGER DEFAULT 4"},
		{"embedding_dimension", "INTEGER"},
		{"embedding_model", "VARCHAR(100) DEFAULT 'BAAI/bge-m3'"},
		{"embedding_base_url", "VARCHAR(500)"},
		{"vector_backend", "VARCHAR(20) DEFAULT 'qdrant'"},
		{"chunk_size", "INTEGER DEFAULT 512"},
		{"chunk_overlap", "INTEGER DEFAULT 64"},
		{"status", "VARCHAR(20) DEFAULT 'active'"},
		{"qdrant_collection", "VARCHAR(50)"},
		{"is_locked", "BOOLEAN DEFAULT 0"},
		{"created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
	}); err != nil {
		return err
	}
	docsExists, _ := tableExists(ctx, tx, "kb_documents")
	if docsExists {
		if err := ensureColumns(ctx, tx, "kb_documents", [][2]string{
			{"source_agent_id", "TEXT"},
			{"item_hash", "VARCHAR(64)"},
			{"processing_stage", "VARCHAR(20)"},
			{"tenant_id", "VARCHAR(36)"},
			{"file_size", "INTEGER"},
			{"storage_path", "VARCHAR(1000)"},
			{"metadata_json", "TEXT"},
			{"created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
		}); err != nil {
			return err
		}
	}
	chunksExists, _ := tableExists(ctx, tx, "kb_chunks")
	if chunksExists {
		if err := ensureColumns(ctx, tx, "kb_chunks", [][2]string{
			{"tenant_id", "VARCHAR(36)"},
			{"vector_id", "VARCHAR(100)"},
			{"content_hash", "VARCHAR(64)"},
			{"created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
		}); err != nil {
			return err
		}
	}

	agentsExists, _ := tableExists(ctx, tx, "agents")
	workspacesExists, _ := tableExists(ctx, tx, "workspaces")

	if agentsExists {
		_, _ = tx.ExecContext(ctx, `
			UPDATE knowledge_bases
			SET workspace_id = (
				SELECT agents.workspace_id FROM agents
				WHERE agents.kb_id = knowledge_bases.id LIMIT 1
			)
			WHERE workspace_id IS NULL`)
	}
	if workspacesExists {
		_, _ = tx.ExecContext(ctx, `
			UPDATE knowledge_bases
			SET workspace_id = (SELECT MIN(id) FROM workspaces)
			WHERE workspace_id IS NULL`)
	}

	if agentsExists {
		if _, err := tx.ExecContext(ctx, `
			UPDATE knowledge_bases
			SET embedding_provider = (
				SELECT agents.embedding_provider FROM agents
				WHERE agents.kb_id = knowledge_bases.id LIMIT 1)
			WHERE (embedding_provider IS NULL OR embedding_provider = '' OR embedding_provider = 'jina')
			  AND EXISTS (SELECT 1 FROM agents WHERE agents.kb_id = knowledge_bases.id
			              AND agents.embedding_provider IS NOT NULL AND agents.embedding_provider != '')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE knowledge_bases
			SET embedding_model = (
				SELECT agents.embedding_model FROM agents
				WHERE agents.kb_id = knowledge_bases.id LIMIT 1)
			WHERE (embedding_model IS NULL OR embedding_model = '' OR embedding_model = 'BAAI/bge-m3')
			  AND EXISTS (SELECT 1 FROM agents WHERE agents.kb_id = knowledge_bases.id
			              AND agents.embedding_model IS NOT NULL AND agents.embedding_model != '')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE knowledge_bases
			SET embedding_base_url = (
				SELECT agents.embedding_api_base FROM agents
				WHERE agents.kb_id = knowledge_bases.id LIMIT 1)
			WHERE (embedding_base_url IS NULL OR embedding_base_url = '')
			  AND EXISTS (SELECT 1 FROM agents WHERE agents.kb_id = knowledge_bases.id
			              AND agents.embedding_api_base IS NOT NULL AND agents.embedding_api_base != '')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE knowledge_bases
			SET embedding_batch_size = (
				SELECT agents.embedding_batch_size FROM agents
				WHERE agents.kb_id = knowledge_bases.id LIMIT 1)
			WHERE (embedding_batch_size IS NULL OR embedding_batch_size = 4)
			  AND EXISTS (SELECT 1 FROM agents WHERE agents.kb_id = knowledge_bases.id
			              AND agents.embedding_batch_size IS NOT NULL AND agents.embedding_batch_size != 4)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE knowledge_bases
			SET embedding_api_key = (
				SELECT CASE
					WHEN agents.embedding_provider = 'jina' THEN agents.jina_api_key
					WHEN agents.embedding_provider = 'siliconflow' THEN agents.siliconflow_api_key
					ELSE COALESCE(agents.jina_api_key, agents.siliconflow_api_key)
				END FROM agents WHERE agents.kb_id = knowledge_bases.id LIMIT 1)
			WHERE embedding_api_key IS NULL
			  AND EXISTS (SELECT 1 FROM agents WHERE agents.kb_id = knowledge_bases.id
			              AND COALESCE(CASE
			                  WHEN agents.embedding_provider = 'jina' THEN agents.jina_api_key
			                  WHEN agents.embedding_provider = 'siliconflow' THEN agents.siliconflow_api_key
			                  ELSE COALESCE(agents.jina_api_key, agents.siliconflow_api_key) END, '') != '')`); err != nil {
			return err
		}
	}

	if docsExists && agentsExists {
		_, _ = tx.ExecContext(ctx, `
			UPDATE kb_documents
			SET source_agent_id = (
				SELECT agents.id FROM agents WHERE agents.kb_id = kb_documents.kb_id LIMIT 1)
			WHERE source_agent_id IS NULL AND filename LIKE 'url\_%' ESCAPE '\'`)
	}

	// Backfill embedding_dimension from the model name.
	rows, err := tx.QueryContext(ctx, "SELECT id, embedding_model FROM knowledge_bases WHERE embedding_dimension IS NULL")
	if err == nil {
		type kbRow struct{ id, model string }
		var pending []kbRow
		for rows.Next() {
			var id string
			var model sql.NullString
			if scanErr := rows.Scan(&id, &model); scanErr == nil {
				pending = append(pending, kbRow{id: id, model: model.String})
			}
		}
		rows.Close()
		for _, row := range pending {
			_, _ = tx.ExecContext(ctx, "UPDATE knowledge_bases SET embedding_dimension = ? WHERE id = ?", fallbackEmbeddingDimension(row.model), row.id)
		}
	}
	return nil
}

func fallbackEmbeddingDimension(model string) int {
	name := strings.ToLower(model)
	switch {
	case strings.Contains(name, "text-embedding-3-large"):
		return 3072
	case strings.Contains(name, "text-embedding-3-small") || strings.Contains(name, "ada"):
		return 1536
	case strings.Contains(name, "jina-embeddings-v2-base-en"):
		return 768
	default:
		return 1024
	}
}

// ---- url_sources legacy agent-scope -> KB-scope -----------------------------

const urlSourcesNewDDL = `
CREATE TABLE url_sources_new (
	id INTEGER PRIMARY KEY,
	kb_id VARCHAR(36) NOT NULL REFERENCES knowledge_bases(id),
	url VARCHAR(1000) NOT NULL,
	normalized_url VARCHAR(1000) NOT NULL,
	status VARCHAR(20) DEFAULT 'pending',
	last_fetch_at DATETIME,
	last_error TEXT,
	title VARCHAR(500),
	content TEXT,
	content_hash VARCHAR(64),
	fetch_metadata TEXT,
	is_indexed BOOLEAN NOT NULL DEFAULT 0,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME
)`

func migrateURLSources(ctx context.Context, tx *sql.Tx) error {
	exists, err := tableExists(ctx, tx, "url_sources")
	if err != nil || !exists {
		return err
	}
	existing, err := tableColumns(ctx, tx, "url_sources")
	if err != nil {
		return err
	}
	if existing["kb_id"] && !existing["agent_id"] {
		return nil
	}
	if !existing["agent_id"] {
		return nil
	}
	agentsExists, _ := tableExists(ctx, tx, "agents")
	if !agentsExists {
		return nil
	}
	targetColumns := []string{
		"id", "kb_id", "url", "normalized_url", "status", "last_fetch_at",
		"last_error", "title", "content", "content_hash", "fetch_metadata",
		"is_indexed", "created_at", "updated_at",
	}
	sourceExpressions := map[string]string{
		"is_indexed": "COALESCE(url_sources.is_indexed, 0)",
	}
	boundFilter := "WHERE agents.kb_id IS NOT NULL"
	if existing["kb_id"] {
		sourceExpressions["kb_id"] = "COALESCE(agents.kb_id, url_sources.kb_id)"
		boundFilter = "WHERE COALESCE(agents.kb_id, url_sources.kb_id) IS NOT NULL"
	} else {
		sourceExpressions["kb_id"] = "agents.kb_id"
	}
	selectList := make([]string, 0, len(targetColumns))
	for _, column := range targetColumns {
		if expr, ok := sourceExpressions[column]; ok {
			selectList = append(selectList, expr)
		} else if existing[column] {
			selectList = append(selectList, "url_sources."+column)
		} else if column == "status" {
			selectList = append(selectList, "'pending'")
		} else {
			selectList = append(selectList, "NULL")
		}
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS url_sources_new"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, urlSourcesNewDDL); err != nil {
		return err
	}
	insertSQL := fmt.Sprintf(
		"INSERT INTO url_sources_new (%s) SELECT %s FROM url_sources JOIN agents ON url_sources.agent_id = agents.id %s",
		strings.Join(targetColumns, ", "), strings.Join(selectList, ", "), boundFilter,
	)
	if _, err := tx.ExecContext(ctx, insertSQL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE url_sources"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "ALTER TABLE url_sources_new RENAME TO url_sources"); err != nil {
		return err
	}
	return dedupeURLSources(ctx, tx)
}

// ---- admin_users -----------------------------------------------------------

func migrateAdminUsers(ctx context.Context, tx *sql.Tx) error {
	if err := ensureColumns(ctx, tx, "admin_users", [][2]string{
		{"role", "VARCHAR(50) NOT NULL DEFAULT 'admin'"},
		{"workspace_id", "INTEGER REFERENCES workspaces(id)"},
	}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE admin_users SET role = 'support' WHERE role = 'readonly'"); err != nil {
		return err
	}
	workspacesExists, _ := tableExists(ctx, tx, "workspaces")
	if !workspacesExists {
		return nil
	}
	var canonical int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM workspaces ORDER BY id LIMIT 1").Scan(&canonical)
	if errors.Is(err, sql.ErrNoRows) {
		res, insertErr := tx.ExecContext(ctx, "INSERT INTO workspaces (name, owner_email, created_at) VALUES ('Default Workspace', 'admin@basjoo.local', CURRENT_TIMESTAMP)")
		if insertErr != nil {
			return insertErr
		}
		canonical, _ = res.LastInsertId()
		quotasExists, _ := tableExists(ctx, tx, "workspace_quotas")
		if quotasExists {
			_, _ = tx.ExecContext(ctx, "INSERT OR IGNORE INTO workspace_quotas (workspace_id, max_agents, max_urls, max_qa_items, max_total_text_mb) VALUES (?, 10, 500, 100, 20)", canonical)
		}
	} else if err != nil {
		return err
	}

	res, err := tx.ExecContext(ctx, "UPDATE admin_users SET workspace_id = ? WHERE workspace_id IS NULL", canonical)
	if err != nil {
		return err
	}
	backfilled, _ := res.RowsAffected()

	if res2, err := tx.ExecContext(ctx, `
		DELETE FROM agent_members
		WHERE id IN (
			SELECT am.id FROM agent_members am
			JOIN admin_users au ON am.admin_user_id = au.id
			JOIN agents a ON am.agent_id = a.id
			WHERE au.role = 'super_admin' AND au.workspace_id IS NOT NULL
			  AND a.workspace_id IS NOT NULL AND au.workspace_id != a.workspace_id
		)`); err == nil {
		_ = res2
	}

	agentsExists, _ := tableExists(ctx, tx, "agents")
	if agentsExists {
		if backfilled > 0 {
			_, _ = tx.ExecContext(ctx, "UPDATE agents SET workspace_id = ?", canonical)
		} else {
			_, _ = tx.ExecContext(ctx, "UPDATE agents SET workspace_id = ? WHERE workspace_id IS NULL", canonical)
		}
	}
	return nil
}

// ---- chat sessions / messages ---------------------------------------------

func migrateChatSessions(ctx context.Context, tx *sql.Tx) error {
	if err := ensureColumns(ctx, tx, "chat_sessions", [][2]string{
		{"locale", "VARCHAR(10) DEFAULT 'zh-CN'"},
		{"visitor_ip", "TEXT"},
		{"visitor_user_agent", "TEXT"},
		{"visitor_country", "TEXT"},
		{"visitor_region", "TEXT"},
		{"visitor_city", "TEXT"},
		{"mode", "VARCHAR(10) DEFAULT 'ai'"},
		{"human_replied_at", "DATETIME"},
		{"active_procedure_id", "VARCHAR(36)"},
		{"procedure_step", "INTEGER DEFAULT 0"},
		{"contact_email", "VARCHAR(255)"},
		{"contact_name", "VARCHAR(100)"},
		{"transcript_sent_at", "DATETIME"},
		{"topic", "VARCHAR(100)"},
		{"sentiment", "VARCHAR(20)"},
		{"outcome", "VARCHAR(20)"},
		{"ai_turn_count", "INTEGER DEFAULT 0"},
		{"closed_by", "VARCHAR(20)"},
		{"message_count", "INTEGER DEFAULT 0"},
		{"total_tokens", "INTEGER DEFAULT 0"},
		{"created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
		{"updated_at", "DATETIME"},
	}); err != nil {
		return err
	}
	_, _ = tx.ExecContext(ctx, "UPDATE chat_sessions SET mode = 'ai' WHERE mode IS NULL OR mode = ''")
	_, _ = tx.ExecContext(ctx, "UPDATE chat_sessions SET ai_turn_count = 0 WHERE ai_turn_count IS NULL")
	return nil
}

func migrateChatMessages(ctx context.Context, tx *sql.Tx) error {
	if err := ensureColumns(ctx, tx, "chat_messages", [][2]string{
		{"sender_type", "TEXT"},
		{"sender_id", "TEXT"},
		{"confidence", "FLOAT"},
		{"is_unanswered", "BOOLEAN DEFAULT 0"},
		{"rating", "INTEGER"},
		{"mode", "VARCHAR(20) DEFAULT 'ai'"},
		{"matched_by", "VARCHAR(20)"},
		{"sources", "TEXT"},
		{"prompt_tokens", "INTEGER"},
		{"completion_tokens", "INTEGER"},
		{"created_at", "DATETIME DEFAULT CURRENT_TIMESTAMP"},
	}); err != nil {
		return err
	}
	_, _ = tx.ExecContext(ctx, "UPDATE chat_messages SET mode = 'ai' WHERE mode IS NULL OR mode = ''")
	return nil
}

// ---- retired column drops --------------------------------------------------

func dropColumnIfPresent(ctx context.Context, tx *sql.Tx, table, column string) error {
	exists, err := tableExists(ctx, tx, table)
	if err != nil || !exists {
		return err
	}
	columns, err := tableColumns(ctx, tx, table)
	if err != nil {
		return err
	}
	if !columns[column] {
		return nil
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA index_list(%s)", table))
	if err != nil {
		return err
	}
	cols, _ := rows.Columns()
	var indexes []string
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if scanErr := rows.Scan(ptrs...); scanErr != nil {
			continue
		}
		if len(values) > 1 {
			var name string
			switch v := values[1].(type) {
			case string:
				name = v
			case []byte:
				name = string(v)
			}
			if name != "" && !strings.HasPrefix(name, "sqlite_autoindex_") {
				indexes = append(indexes, name)
			}
		}
	}
	rows.Close()
	for _, indexName := range indexes {
		infoRows, infoErr := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA index_info('%s')", strings.ReplaceAll(indexName, "'", "''")))
		if infoErr != nil {
			continue
		}
		infoCols, _ := infoRows.Columns()
		depends := false
		for infoRows.Next() {
			vals := make([]any, len(infoCols))
			ptrs := make([]any, len(infoCols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if infoRows.Scan(ptrs...) == nil && len(vals) > 2 {
				var colName string
				switch v := vals[2].(type) {
				case string:
					colName = v
				case []byte:
					colName = string(v)
				}
				if colName == column {
					depends = true
				}
			}
		}
		infoRows.Close()
		if depends {
			if _, dropErr := tx.ExecContext(ctx, "DROP INDEX IF EXISTS "+indexName); dropErr != nil {
				return dropErr
			}
		}
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", table, column))
	return err
}

func dropRetiredAgentColumns(ctx context.Context, tx *sql.Tx) error {
	for _, column := range []string{"agent_type", "channel_mode"} {
		if err := dropColumnIfPresent(ctx, tx, "agents", column); err != nil {
			return err
		}
	}
	return nil
}

func dropRetiredAgentOptionColumns(ctx context.Context, tx *sql.Tx) error {
	for _, column := range []string{"escalation_rules", "fallback_model", "fallback_api_key"} {
		if err := dropColumnIfPresent(ctx, tx, "agents", column); err != nil {
			return err
		}
	}
	return nil
}

func dropRetiredQuotaColumns(ctx context.Context, tx *sql.Tx) error {
	for _, column := range []string{"max_messages_per_day", "used_messages_today", "last_message_reset"} {
		if err := dropColumnIfPresent(ctx, tx, "workspace_quotas", column); err != nil {
			return err
		}
	}
	return nil
}

func dropRetiredChatMessageColumns(ctx context.Context, tx *sql.Tx) error {
	return dropColumnIfPresent(ctx, tx, "chat_messages", "degraded")
}

// ---- dedupe helpers --------------------------------------------------------

func dedupeAgentsKBID(ctx context.Context, tx *sql.Tx) error {
	exists, _ := tableExists(ctx, tx, "agents")
	if !exists {
		return nil
	}
	columns, _ := tableColumns(ctx, tx, "agents")
	if !columns["kb_id"] {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT kb_id FROM agents WHERE kb_id IS NOT NULL GROUP BY kb_id HAVING COUNT(*) > 1")
	if err != nil {
		return err
	}
	var duplicates []string
	for rows.Next() {
		var kbID string
		if err := rows.Scan(&kbID); err == nil {
			duplicates = append(duplicates, kbID)
		}
	}
	rows.Close()
	for _, kbID := range duplicates {
		bindings, err := tx.QueryContext(ctx, "SELECT rowid FROM agents WHERE kb_id = ? ORDER BY COALESCE(created_at, ''), rowid", kbID)
		if err != nil {
			return err
		}
		var rowids []int64
		for bindings.Next() {
			var rowid int64
			if err := bindings.Scan(&rowid); err == nil {
				rowids = append(rowids, rowid)
			}
		}
		bindings.Close()
		for _, rowid := range rowids[min(1, len(rowids)):] {
			if _, err := tx.ExecContext(ctx, "UPDATE agents SET kb_id = NULL WHERE rowid = ?", rowid); err != nil {
				return err
			}
		}
	}
	return nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func dedupeActiveChatSessions(ctx context.Context, tx *sql.Tx) error {
	exists, _ := tableExists(ctx, tx, "chat_sessions")
	if !exists {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		DELETE FROM chat_sessions
		WHERE status != 'closed'
		  AND id NOT IN (
			SELECT id FROM (
				SELECT MAX(id) AS id FROM chat_sessions
				WHERE status != 'closed'
				GROUP BY agent_id, session_id
			)
		)`)
	return err
}

func dedupeURLSources(ctx context.Context, tx *sql.Tx) error {
	exists, _ := tableExists(ctx, tx, "url_sources")
	if !exists {
		return nil
	}
	columns, _ := tableColumns(ctx, tx, "url_sources")
	if !columns["kb_id"] || !columns["normalized_url"] {
		return nil
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM url_sources WHERE id NOT IN (SELECT MIN(id) FROM url_sources GROUP BY kb_id, normalized_url)")
	return err
}

func dedupeQAItems(ctx context.Context, tx *sql.Tx) error {
	exists, _ := tableExists(ctx, tx, "qa_items")
	if !exists {
		return nil
	}
	columns, _ := tableColumns(ctx, tx, "qa_items")
	if !columns["kb_id"] || !columns["question"] {
		return nil
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM qa_items WHERE rowid NOT IN (SELECT MIN(rowid) FROM qa_items GROUP BY kb_id, question)")
	return err
}

func dedupeAgentMembers(ctx context.Context, tx *sql.Tx) error {
	exists, _ := tableExists(ctx, tx, "agent_members")
	if !exists {
		return nil
	}
	columns, _ := tableColumns(ctx, tx, "agent_members")
	if !columns["agent_id"] || !columns["admin_user_id"] {
		return nil
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM agent_members WHERE rowid NOT IN (SELECT MIN(rowid) FROM agent_members GROUP BY agent_id, admin_user_id)")
	return err
}

func dedupeWorkspaceQuotas(ctx context.Context, tx *sql.Tx) error {
	exists, _ := tableExists(ctx, tx, "workspace_quotas")
	if !exists {
		return nil
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM workspace_quotas WHERE rowid NOT IN (SELECT MIN(rowid) FROM workspace_quotas GROUP BY workspace_id)")
	return err
}

// ---- bootstrap -------------------------------------------------------------

// InitBootstrap mirrors database.py:init_db's workspace/quota/default-agent
// bootstrap. It is safe to call repeatedly.
func InitBootstrap(ctx context.Context, db *sql.DB, cfg *config.Config) error {
	return WithTx(ctx, db, func(tx *sql.Tx) error {
		var workspaceID int64
		err := tx.QueryRowContext(ctx, "SELECT id FROM workspaces WHERE owner_email = 'admin@basjoo.com'").Scan(&workspaceID)
		createdWorkspace := false
		if errors.Is(err, sql.ErrNoRows) {
			res, insertErr := tx.ExecContext(ctx,
				"INSERT INTO workspaces (name, owner_email, example_seed_state) VALUES ('Default Workspace', 'admin@basjoo.com', 'pending')")
			if insertErr != nil {
				return insertErr
			}
			workspaceID, err = res.LastInsertId()
			if err != nil {
				return err
			}
			createdWorkspace = true
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO workspace_quotas
				(workspace_id, max_agents, max_urls, max_qa_items, max_total_text_mb, used_urls, used_qa_items, used_total_text_mb)
				VALUES (?, 10, 500, 100, 20, 0, 0, 0)`, workspaceID); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}

		var existingAgentID string
		agentErr := tx.QueryRowContext(ctx,
			"SELECT id FROM agents WHERE workspace_id = ? LIMIT 1", workspaceID).Scan(&existingAgentID)
		if errors.Is(agentErr, sql.ErrNoRows) {
			if cfg != nil && cfg.CreateDefaultAgentOnBootstrap {
				if err := createDefaultAgent(ctx, tx, workspaceID, cfg); err != nil {
					return err
				}
			}
		} else if agentErr != nil {
			return agentErr
		}
		_ = createdWorkspace
		return nil
	})
}

func createDefaultAgent(ctx context.Context, tx *sql.Tx, workspaceID int64, cfg *config.Config) error {
	agentID := strings.TrimSpace(cfg.DefaultAgentID)
	if !config.IsValidAgentID(agentID) {
		buf := make([]byte, 6)
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		agentID = "agt_" + hex.EncodeToString(buf)
	}
	storedKey := cfg.DeepSeekAPIKey
	if storedKey != "" {
		enc := crypto.NewEncryptorFromConfig(cfg.EncryptionKey, cfg.EncryptionKeyFile)
		storedKey = enc.Encrypt(storedKey)
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO agents (
			id, workspace_id, name, description, system_prompt, model,
			temperature, max_tokens, api_key, api_base, provider_type,
			top_k, similarity_threshold, enable_context
		) VALUES (?, ?, 'AI Agent', 'Default AI Customer Service Agent',
			'You are a helpful customer service assistant.',
			'deepseek-v4-flash', 0.7, 1024, ?, 'https://api.deepseek.com/v1',
			'deepseek', 5, ?, 0)`,
		agentID, workspaceID, storedKey, defaultSimilarityThreshold)
	return err
}
