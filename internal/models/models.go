package models

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// FlexTime parses the datetime spellings SQLite/SQLAlchemy can produce and
// marshals as RFC3339 JSON.
type FlexTime struct {
	time.Time
}

var flexTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999-0700",
	"2006-01-02 15:04:05.999999999 -07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02",
}

// ParseFlexTime parses any supported SQLite / ISO datetime string.
func ParseFlexTime(value string) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}, nil
	}
	// Normalise a trailing Z on SQLite-style timestamps.
	candidates := []string{trimmed}
	if strings.HasSuffix(trimmed, "Z") && strings.Contains(trimmed, " ") {
		candidates = append(candidates, strings.TrimSuffix(trimmed, "Z")+"+00:00")
	}
	for _, layout := range flexTimeLayouts {
		for _, candidate := range candidates {
			if parsed, err := time.Parse(layout, candidate); err == nil {
				return parsed, nil
			}
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q", value)
}

func (t *FlexTime) Scan(src any) error {
	if src == nil {
		t.Time = time.Time{}
		return nil
	}
	switch value := src.(type) {
	case time.Time:
		t.Time = value
		return nil
	case []byte:
		parsed, err := ParseFlexTime(string(value))
		if err != nil {
			return err
		}
		t.Time = parsed
		return nil
	case string:
		parsed, err := ParseFlexTime(value)
		if err != nil {
			return err
		}
		t.Time = parsed
		return nil
	case int64:
		t.Time = time.Unix(value, 0).UTC()
		return nil
	default:
		return fmt.Errorf("cannot scan %T into FlexTime", src)
	}
}

func (t FlexTime) Value() (driver.Value, error) {
	if t.IsZero() {
		return nil, nil
	}
	return t.Time, nil
}

func (t FlexTime) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(t.Time.Format(time.RFC3339Nano))
}

func (t *FlexTime) UnmarshalJSON(data []byte) error {
	if string(data) == "null" || len(data) == 0 {
		t.Time = time.Time{}
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := ParseFlexTime(raw)
	if err != nil {
		return err
	}
	t.Time = parsed
	return nil
}

// NullFlexTime is a nullable FlexTime.
type NullFlexTime struct {
	Time  time.Time
	Valid bool
}

func (t *NullFlexTime) Scan(src any) error {
	if src == nil {
		t.Time = time.Time{}
		t.Valid = false
		return nil
	}
	var ft FlexTime
	if err := ft.Scan(src); err != nil {
		return err
	}
	t.Time = ft.Time
	t.Valid = true
	return nil
}

func (t NullFlexTime) Value() (driver.Value, error) {
	if !t.Valid || t.Time.IsZero() {
		return nil, nil
	}
	return t.Time, nil
}

func (t NullFlexTime) MarshalJSON() ([]byte, error) {
	if !t.Valid || t.Time.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(t.Time.Format(time.RFC3339Nano))
}

func (t *NullFlexTime) UnmarshalJSON(data []byte) error {
	if string(data) == "null" || len(data) == 0 {
		t.Time = time.Time{}
		t.Valid = false
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := ParseFlexTime(raw)
	if err != nil {
		return err
	}
	t.Time = parsed
	t.Valid = true
	return nil
}

// Workspace is the workspaces table.
type Workspace struct {
	ID               int64    `db:"id" json:"id"`
	Name             string   `db:"name" json:"name"`
	OwnerEmail       string   `db:"owner_email" json:"owner_email"`
	CreatedAt        FlexTime `db:"created_at" json:"created_at"`
	ExampleSeedState string   `db:"example_seed_state" json:"example_seed_state"`
}

// Agent is the agents table (all active + legacy columns).
type Agent struct {
	ID                   string       `db:"id" json:"id"`
	WorkspaceID          int64        `db:"workspace_id" json:"workspace_id"`
	Name                 string       `db:"name" json:"name"`
	Description          *string      `db:"description" json:"description,omitempty"`
	Avatar               *string      `db:"avatar" json:"avatar,omitempty"`
	SystemPrompt         string       `db:"system_prompt" json:"system_prompt"`
	Model                string       `db:"model" json:"model"`
	Temperature          float64      `db:"temperature" json:"temperature"`
	MaxTokens            int          `db:"max_tokens" json:"max_tokens"`
	APIKey               *string      `db:"api_key" json:"api_key,omitempty"`
	APIBase              *string      `db:"api_base" json:"api_base,omitempty"`
	JinaAPIKey           *string      `db:"jina_api_key" json:"jina_api_key,omitempty"`
	SiliconFlowAPIKey    *string      `db:"siliconflow_api_key" json:"siliconflow_api_key,omitempty"`
	ProviderType         *string      `db:"provider_type" json:"provider_type,omitempty"`
	AzureEndpoint        *string      `db:"azure_endpoint" json:"azure_endpoint,omitempty"`
	AzureDeploymentName  *string      `db:"azure_deployment_name" json:"azure_deployment_name,omitempty"`
	AzureAPIVersion      *string      `db:"azure_api_version" json:"azure_api_version,omitempty"`
	AnthropicVersion     *string      `db:"anthropic_version" json:"anthropic_version,omitempty"`
	GoogleProjectID      *string      `db:"google_project_id" json:"google_project_id,omitempty"`
	GoogleRegion         *string      `db:"google_region" json:"google_region,omitempty"`
	ProviderConfig       *string      `db:"provider_config" json:"provider_config,omitempty"`
	EmbeddingProvider    string       `db:"embedding_provider" json:"embedding_provider"`
	EmbeddingAPIBase     *string      `db:"embedding_api_base" json:"embedding_api_base,omitempty"` // legacy: agents.embedding_api_base
	EmbeddingModel       string       `db:"embedding_model" json:"embedding_model"`
	EmbeddingBatchSize   int          `db:"embedding_batch_size" json:"embedding_batch_size"`
	KBSetupCompleted     bool         `db:"kb_setup_completed" json:"kb_setup_completed"`
	CrawlMaxDepth        int          `db:"crawl_max_depth" json:"crawl_max_depth"`
	CrawlMaxPages        int          `db:"crawl_max_pages" json:"crawl_max_pages"`
	URLFetchIntervalDays int          `db:"url_fetch_interval_days" json:"url_fetch_interval_days"`
	EnableAutoFetch      bool         `db:"enable_auto_fetch" json:"enable_auto_fetch"`
	TopK                 int          `db:"top_k" json:"top_k"`
	SimilarityThreshold  float64      `db:"similarity_threshold" json:"similarity_threshold"`
	EnableContext        bool         `db:"enable_context" json:"enable_context"`
	RateLimitPerMinute   int          `db:"rate_limit_per_minute" json:"rate_limit_per_minute"`
	RestrictedReply      *string      `db:"restricted_reply" json:"restricted_reply,omitempty"`
	LastErrorCode        *string      `db:"last_error_code" json:"last_error_code,omitempty"`
	LastErrorMessage     *string      `db:"last_error_message" json:"last_error_message,omitempty"`
	LastErrorAt          NullFlexTime `db:"last_error_at" json:"last_error_at,omitempty"`
	AllowedWidgetOrigins *string      `db:"allowed_widget_origins" json:"allowed_widget_origins,omitempty"`
	PersonaType          string       `db:"persona_type" json:"persona_type"`
	WidgetTitle          *string      `db:"widget_title" json:"widget_title,omitempty"`
	WidgetColor          *string      `db:"widget_color" json:"widget_color,omitempty"`
	WelcomeMessage       *string      `db:"welcome_message" json:"welcome_message,omitempty"`
	HistoryDays          int          `db:"history_days" json:"history_days"`
	ExcludedPaths        *string      `db:"excluded_paths" json:"excluded_paths,omitempty"`
	DisplayMode          string       `db:"display_mode" json:"display_mode"`
	InlineContainer      *string      `db:"inline_container" json:"inline_container,omitempty"`
	Starters             *string      `db:"starters" json:"starters,omitempty"`
	WidgetCards          *string      `db:"widget_cards" json:"widget_cards,omitempty"`
	TrafficPercentage    int          `db:"traffic_percentage" json:"traffic_percentage"`
	BusinessHours        *string      `db:"business_hours" json:"business_hours,omitempty"`
	AwayMessage          *string      `db:"away_message" json:"away_message,omitempty"`
	AIDisclosure         *string      `db:"ai_disclosure" json:"ai_disclosure,omitempty"`
	PrechatMode          string       `db:"prechat_mode" json:"prechat_mode"`
	FixedFacts           *string      `db:"fixed_facts" json:"fixed_facts,omitempty"`
	FallbackMode         string       `db:"fallback_mode" json:"fallback_mode"`
	IdentitySecret       *string      `db:"identity_secret" json:"identity_secret,omitempty"`
	WebhookURL           *string      `db:"webhook_url" json:"webhook_url,omitempty"`
	WebhookSecret        *string      `db:"webhook_secret" json:"webhook_secret,omitempty"`
	IsActive             bool         `db:"is_active" json:"is_active"`
	DeletedAt            NullFlexTime `db:"deleted_at" json:"deleted_at,omitempty"`
	PurgeAfter           NullFlexTime `db:"purge_after" json:"purge_after,omitempty"`
	CreatedAt            FlexTime     `db:"created_at" json:"created_at"`
	UpdatedAt            NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
	KBID                 *string      `db:"kb_id" json:"kb_id,omitempty"`
}

// URLSource is the url_sources table (KB-scoped).
type URLSource struct {
	ID            int64        `db:"id" json:"id"`
	KBID          string       `db:"kb_id" json:"kb_id"`
	URL           string       `db:"url" json:"url"`
	NormalizedURL string       `db:"normalized_url" json:"normalized_url"`
	Status        string       `db:"status" json:"status"`
	LastFetchAt   NullFlexTime `db:"last_fetch_at" json:"last_fetch_at,omitempty"`
	LastError     *string      `db:"last_error" json:"last_error,omitempty"`
	Title         *string      `db:"title" json:"title,omitempty"`
	Content       *string      `db:"content" json:"content,omitempty"`
	ContentHash   *string      `db:"content_hash" json:"content_hash,omitempty"`
	FetchMetadata *string      `db:"fetch_metadata" json:"fetch_metadata,omitempty"`
	IsIndexed     bool         `db:"is_indexed" json:"is_indexed"`
	CreatedAt     FlexTime     `db:"created_at" json:"created_at"`
	UpdatedAt     NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
}

// KnowledgeFile is the legacy knowledge_files table.
type KnowledgeFile struct {
	ID           string       `db:"id" json:"id"`
	AgentID      string       `db:"agent_id" json:"agent_id"`
	Filename     string       `db:"filename" json:"filename"`
	FileSize     *int64       `db:"file_size" json:"file_size,omitempty"`
	FileType     *string      `db:"file_type" json:"file_type,omitempty"`
	Status       *string      `db:"status" json:"status,omitempty"`
	ErrorMessage *string      `db:"error_message" json:"error_message,omitempty"`
	MetadataJSON *string      `db:"metadata_json" json:"metadata_json,omitempty"`
	CreatedAt    FlexTime     `db:"created_at" json:"created_at"`
	UpdatedAt    NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
}

// ChatSession is the chat_sessions table.
type ChatSession struct {
	ID                string       `db:"id" json:"id"`
	AgentID           string       `db:"agent_id" json:"agent_id"`
	SessionID         string       `db:"session_id" json:"session_id"`
	Locale            *string      `db:"locale" json:"locale,omitempty"`
	VisitorID         *string      `db:"visitor_id" json:"visitor_id,omitempty"`
	VisitorIP         *string      `db:"visitor_ip" json:"visitor_ip,omitempty"`
	VisitorUserAgent  *string      `db:"visitor_user_agent" json:"visitor_user_agent,omitempty"`
	VisitorCountry    *string      `db:"visitor_country" json:"visitor_country,omitempty"`
	VisitorRegion     *string      `db:"visitor_region" json:"visitor_region,omitempty"`
	VisitorCity       *string      `db:"visitor_city" json:"visitor_city,omitempty"`
	Status            string       `db:"status" json:"status"`
	ClosedBy          *string      `db:"closed_by" json:"closed_by,omitempty"`
	Mode              string       `db:"mode" json:"mode"`
	HumanRepliedAt    NullFlexTime `db:"human_replied_at" json:"human_replied_at,omitempty"`
	ContactEmail      *string      `db:"contact_email" json:"contact_email,omitempty"`
	ContactName       *string      `db:"contact_name" json:"contact_name,omitempty"`
	TranscriptSentAt  NullFlexTime `db:"transcript_sent_at" json:"transcript_sent_at,omitempty"`
	ActiveProcedureID *string      `db:"active_procedure_id" json:"active_procedure_id,omitempty"`
	ProcedureStep     int          `db:"procedure_step" json:"procedure_step"`
	Topic             *string      `db:"topic" json:"topic,omitempty"`
	Sentiment         *string      `db:"sentiment" json:"sentiment,omitempty"`
	Outcome           *string      `db:"outcome" json:"outcome,omitempty"`
	AITurnCount       int          `db:"ai_turn_count" json:"ai_turn_count"`
	MessageCount      int          `db:"message_count" json:"message_count"`
	TotalTokens       int          `db:"total_tokens" json:"total_tokens"`
	CreatedAt         FlexTime     `db:"created_at" json:"created_at"`
	UpdatedAt         NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
}

// ChatMessage is the chat_messages table.
type ChatMessage struct {
	ID               int64    `db:"id" json:"id"`
	SessionID        string   `db:"session_id" json:"session_id"`
	Role             string   `db:"role" json:"role"`
	Content          string   `db:"content" json:"content"`
	SenderType       *string  `db:"sender_type" json:"sender_type,omitempty"`
	SenderID         *string  `db:"sender_id" json:"sender_id,omitempty"`
	Confidence       *float64 `db:"confidence" json:"confidence,omitempty"`
	IsUnanswered     bool     `db:"is_unanswered" json:"is_unanswered"`
	Rating           *int     `db:"rating" json:"rating,omitempty"`
	Mode             string   `db:"mode" json:"mode"`
	MatchedBy        *string  `db:"matched_by" json:"matched_by,omitempty"`
	Sources          *string  `db:"sources" json:"sources,omitempty"`
	PromptTokens     *int     `db:"prompt_tokens" json:"prompt_tokens,omitempty"`
	CompletionTokens *int     `db:"completion_tokens" json:"completion_tokens,omitempty"`
	CreatedAt        FlexTime `db:"created_at" json:"created_at"`
}

// ChatAttachment is the chat_attachments table (#71).
type ChatAttachment struct {
	ID          string   `db:"id" json:"id"`
	SessionID   string   `db:"session_id" json:"session_id"`
	MessageID   *int64   `db:"message_id" json:"message_id,omitempty"`
	Kind        string   `db:"kind" json:"kind"`
	Filename    string   `db:"filename" json:"filename"`
	Mime        *string  `db:"mime" json:"mime,omitempty"`
	SizeBytes   int64    `db:"size_bytes" json:"size_bytes"`
	Status      string   `db:"status" json:"status"`
	TextContent *string  `db:"text_content" json:"text_content,omitempty"`
	CreatedAt   FlexTime `db:"created_at" json:"created_at"`
}

// WorkspaceQuota is the workspace_quotas table.
type WorkspaceQuota struct {
	ID              int64        `db:"id" json:"id"`
	WorkspaceID     int64        `db:"workspace_id" json:"workspace_id"`
	MaxAgents       int          `db:"max_agents" json:"max_agents"`
	MaxURLs         int          `db:"max_urls" json:"max_urls"`
	MaxQAItems      int          `db:"max_qa_items" json:"max_qa_items"`
	MaxTotalTextMB  int          `db:"max_total_text_mb" json:"max_total_text_mb"`
	UsedURLs        int          `db:"used_urls" json:"used_urls"`
	UsedQAItems     int          `db:"used_qa_items" json:"used_qa_items"`
	UsedTotalTextMB float64      `db:"used_total_text_mb" json:"used_total_text_mb"`
	CreatedAt       FlexTime     `db:"created_at" json:"created_at"`
	UpdatedAt       NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
}

// AgentMember is the agent_members table.
type AgentMember struct {
	ID          int64    `db:"id" json:"id"`
	AgentID     string   `db:"agent_id" json:"agent_id"`
	AdminUserID int64    `db:"admin_user_id" json:"admin_user_id"`
	Role        string   `db:"role" json:"role"`
	CreatedAt   FlexTime `db:"created_at" json:"created_at"`
}

// IndexJob is the legacy index_jobs table.
type IndexJob struct {
	ID           string       `db:"id" json:"id"`
	AgentID      string       `db:"agent_id" json:"agent_id"`
	JobType      string       `db:"job_type" json:"job_type"`
	Status       *string      `db:"status" json:"status,omitempty"`
	Params       *string      `db:"params" json:"params,omitempty"`
	Result       *string      `db:"result" json:"result,omitempty"`
	ErrorMessage *string      `db:"error_message" json:"error_message,omitempty"`
	CreatedAt    FlexTime     `db:"created_at" json:"created_at"`
	StartedAt    NullFlexTime `db:"started_at" json:"started_at,omitempty"`
	CompletedAt  NullFlexTime `db:"completed_at" json:"completed_at,omitempty"`
}

// AdminUser is the admin_users table.
type AdminUser struct {
	ID             int64    `db:"id" json:"id"`
	Email          string   `db:"email" json:"email"`
	HashedPassword string   `db:"hashed_password" json:"-"`
	Name           string   `db:"name" json:"name"`
	IsActive       bool     `db:"is_active" json:"is_active"`
	Role           string   `db:"role" json:"role"`
	WorkspaceID    *int64   `db:"workspace_id" json:"workspace_id,omitempty"`
	CreatedAt      FlexTime `db:"created_at" json:"created_at"`
}

// Tenant is the legacy tenants table.
type Tenant struct {
	ID        string   `db:"id" json:"id"`
	Name      string   `db:"name" json:"name"`
	Slug      string   `db:"slug" json:"slug"`
	Plan      string   `db:"plan" json:"plan"`
	CreatedAt FlexTime `db:"created_at" json:"created_at"`
}

// KnowledgeBase is the knowledge_bases table.
type KnowledgeBase struct {
	ID                 string   `db:"id" json:"id"`
	TenantID           *string  `db:"tenant_id" json:"tenant_id,omitempty"`
	WorkspaceID        int64    `db:"workspace_id" json:"workspace_id"`
	Name               string   `db:"name" json:"name"`
	EmbeddingProvider  string   `db:"embedding_provider" json:"embedding_provider"`
	EmbeddingAPIKey    *string  `db:"embedding_api_key" json:"embedding_api_key,omitempty"`
	EmbeddingBatchSize int      `db:"embedding_batch_size" json:"embedding_batch_size"`
	EmbeddingDimension *int     `db:"embedding_dimension" json:"embedding_dimension,omitempty"`
	EmbeddingModel     string   `db:"embedding_model" json:"embedding_model"`
	EmbeddingBaseURL   *string  `db:"embedding_base_url" json:"embedding_base_url,omitempty"`
	VectorBackend      string   `db:"vector_backend" json:"vector_backend"`
	QdrantCollection   string   `db:"qdrant_collection" json:"qdrant_collection"`
	IsLocked           bool     `db:"is_locked" json:"is_locked"`
	ChunkSize          int      `db:"chunk_size" json:"chunk_size"`
	ChunkOverlap       int      `db:"chunk_overlap" json:"chunk_overlap"`
	Status             string   `db:"status" json:"status"`
	ErrorMessage       *string  `db:"error_message" json:"error_message,omitempty"`
	CreatedAt          FlexTime `db:"created_at" json:"created_at"`
}

// KbDocument is the kb_documents table.
type KbDocument struct {
	ID              string   `db:"id" json:"id"`
	KBID            string   `db:"kb_id" json:"kb_id"`
	TenantID        *string  `db:"tenant_id" json:"tenant_id,omitempty"`
	SourceAgentID   *string  `db:"source_agent_id" json:"source_agent_id,omitempty"`
	Filename        string   `db:"filename" json:"filename"`
	FileType        *string  `db:"file_type" json:"file_type,omitempty"`
	Status          *string  `db:"status" json:"status,omitempty"`
	ChunkCount      *int     `db:"chunk_count" json:"chunk_count,omitempty"`
	ErrorMessage    *string  `db:"error_message" json:"error_message,omitempty"`
	ItemHash        *string  `db:"item_hash" json:"item_hash,omitempty"`
	ProcessingStage *string  `db:"processing_stage" json:"processing_stage,omitempty"`
	FileSize        *int64   `db:"file_size" json:"file_size,omitempty"`
	StoragePath     *string  `db:"storage_path" json:"storage_path,omitempty"`
	MetadataJSON    *string  `db:"metadata_json" json:"metadata_json,omitempty"`
	CreatedAt       FlexTime `db:"created_at" json:"created_at"`
}

// KbChunk is the kb_chunks table.
type KbChunk struct {
	ID          string   `db:"id" json:"id"`
	KBID        string   `db:"kb_id" json:"kb_id"`
	DocID       string   `db:"doc_id" json:"doc_id"`
	TenantID    *string  `db:"tenant_id" json:"tenant_id,omitempty"`
	VectorID    *string  `db:"vector_id" json:"vector_id,omitempty"`
	ChunkIndex  int      `db:"chunk_index" json:"chunk_index"`
	ContentHash *string  `db:"content_hash" json:"content_hash,omitempty"`
	CreatedAt   FlexTime `db:"created_at" json:"created_at"`
}

// QaItem is the qa_items table.
type QaItem struct {
	ID              string       `db:"id" json:"id"`
	KBID            string       `db:"kb_id" json:"kb_id"`
	Question        string       `db:"question" json:"question"`
	Answer          string       `db:"answer" json:"answer"`
	Enabled         bool         `db:"enabled" json:"enabled"`
	Hits            int          `db:"hits" json:"hits"`
	LastHitAt       NullFlexTime `db:"last_hit_at" json:"last_hit_at,omitempty"`
	Keywords        *string      `db:"keywords" json:"keywords,omitempty"`
	Source          string       `db:"source" json:"source"`
	SourceMessageID *int64       `db:"source_message_id" json:"source_message_id,omitempty"`
	EmbeddingHash   *string      `db:"embedding_hash" json:"embedding_hash,omitempty"`
	CreatedAt       FlexTime     `db:"created_at" json:"created_at"`
	UpdatedAt       NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
}

// Procedure is the procedures table.
type Procedure struct {
	ID        string       `db:"id" json:"id"`
	AgentID   string       `db:"agent_id" json:"agent_id"`
	Name      string       `db:"name" json:"name"`
	Steps     string       `db:"steps" json:"steps"`
	Enabled   bool         `db:"enabled" json:"enabled"`
	CreatedAt FlexTime     `db:"created_at" json:"created_at"`
	UpdatedAt NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
}

// Lead is the leads table.
type Lead struct {
	ID          string       `db:"id" json:"id"`
	AgentID     string       `db:"agent_id" json:"agent_id"`
	WorkspaceID *int64       `db:"workspace_id" json:"workspace_id,omitempty"`
	SessionID   *string      `db:"session_id" json:"session_id,omitempty"`
	Name        *string      `db:"name" json:"name,omitempty"`
	Email       *string      `db:"email" json:"email,omitempty"`
	Phone       *string      `db:"phone" json:"phone,omitempty"`
	Message     *string      `db:"message" json:"message,omitempty"`
	Source      string       `db:"source" json:"source"`
	PageURL     *string      `db:"page_url" json:"page_url,omitempty"`
	Contacted   bool         `db:"contacted" json:"contacted"`
	ContactedAt NullFlexTime `db:"contacted_at" json:"contacted_at,omitempty"`
	UpdatedAt   NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
	CreatedAt   FlexTime     `db:"created_at" json:"created_at"`
}

// ReplyMacro is the reply_macros table (#74).
type ReplyMacro struct {
	ID          string       `db:"id" json:"id"`
	WorkspaceID int64        `db:"workspace_id" json:"workspace_id"`
	Name        string       `db:"name" json:"name"`
	Body        string       `db:"body" json:"body"`
	CreatedBy   *int64       `db:"created_by" json:"created_by,omitempty"`
	CreatedAt   FlexTime     `db:"created_at" json:"created_at"`
	UpdatedAt   NullFlexTime `db:"updated_at" json:"updated_at,omitempty"`
}

// Webhook is the webhooks table (#47).
type Webhook struct {
	ID        string   `db:"id" json:"id"`
	AgentID   string   `db:"agent_id" json:"agent_id"`
	URL       string   `db:"url" json:"url"`
	Events    string   `db:"events" json:"events"`
	Enabled   bool     `db:"enabled" json:"enabled"`
	CreatedAt FlexTime `db:"created_at" json:"created_at"`
}

// WebhookDelivery is the webhook_deliveries table (#47).
type WebhookDelivery struct {
	ID            string       `db:"id" json:"id"`
	AgentID       string       `db:"agent_id" json:"agent_id"`
	Event         string       `db:"event" json:"event"`
	Payload       string       `db:"payload" json:"payload"`
	Status        string       `db:"status" json:"status"`
	Attempts      int          `db:"attempts" json:"attempts"`
	LastError     *string      `db:"last_error" json:"last_error,omitempty"`
	NextAttemptAt NullFlexTime `db:"next_attempt_at" json:"next_attempt_at,omitempty"`
	DeliveredAt   NullFlexTime `db:"delivered_at" json:"delivered_at,omitempty"`
	CreatedAt     FlexTime     `db:"created_at" json:"created_at"`
}

// VectorCollection / VectorPoint mirror the built-in SQLite vector store.
type VectorCollection struct {
	Name      string   `db:"name" json:"name"`
	Dimension int      `db:"dimension" json:"dimension"`
	CreatedAt FlexTime `db:"created_at" json:"created_at"`
}

type VectorPoint struct {
	Collection string  `db:"collection" json:"collection"`
	ID         string  `db:"id" json:"id"`
	KBID       string  `db:"kb_id" json:"kb_id"`
	DocID      *string `db:"doc_id" json:"doc_id,omitempty"`
	Vector     []byte  `db:"vector" json:"-"`
	Payload    string  `db:"payload" json:"payload"`
}

// ErrInvalidTime is returned when a time string cannot be parsed.
var ErrInvalidTime = errors.New("invalid time")
