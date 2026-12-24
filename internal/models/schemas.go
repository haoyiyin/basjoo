package models

import "encoding/json"

// This file mirrors backend/api/v1/schemas.py (and the TypeScript interfaces in
// frontend-nextjs/src/services/api.ts). Field tags are exact snake_case wire
// names. Response structs with list fields implement MarshalJSON so a zero
// value serialises `[]` rather than null, matching Pydantic default_factory.

// ========== Chat & Context Schemas ==========

type PrechatSubmission struct {
	Name  *string `json:"name"`
	Email *string `json:"email"`
}

type ChatRequest struct {
	AgentID       string             `json:"agent_id"`
	Message       string             `json:"message"`
	Locale        *string            `json:"locale,omitempty"`
	SessionID     *string            `json:"session_id,omitempty"`
	VisitorID     *string            `json:"visitor_id,omitempty"`
	Timezone      *string            `json:"timezone,omitempty"`
	Params        map[string]any     `json:"params,omitempty"`
	Preview       bool               `json:"preview,omitempty"`
	ContextBefore *string            `json:"context_before,omitempty"`
	ContextAfter  *string            `json:"context_after,omitempty"`
	Prechat       *PrechatSubmission `json:"prechat,omitempty"`
	AttachmentIDs []string           `json:"attachment_ids,omitempty"`
}

type ChatAttachmentPayload struct {
	ID        string       `json:"id"`
	SessionID *string      `json:"session_id"`
	MessageID *int64       `json:"message_id"`
	Kind      string       `json:"kind"`
	Filename  string       `json:"filename"`
	Mime      *string      `json:"mime"`
	SizeBytes int64        `json:"size_bytes"`
	Status    string       `json:"status"`
	CreatedAt NullFlexTime `json:"created_at"`
}

type SourceItem struct {
	Type     string  `json:"type"`
	Title    *string `json:"title"`
	URL      *string `json:"url"`
	Snippet  *string `json:"snippet"`
	Filename *string `json:"filename"`
}

type UsageInfo struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type ChatResponse struct {
	Reply          string       `json:"reply"`
	Sources        []SourceItem `json:"sources"`
	Usage          *UsageInfo   `json:"usage"`
	SessionID      *string      `json:"session_id"`
	MessageID      *int64       `json:"message_id"`
	TakenOver      bool         `json:"taken_over"`
	Mode           string       `json:"mode"`
	NoAnswerReason *string      `json:"no_answer_reason"`
	MatchedBy      *string      `json:"matched_by"`
}

func (r ChatResponse) MarshalJSON() ([]byte, error) {
	type alias ChatResponse
	if r.Sources == nil {
		r.Sources = []SourceItem{}
	}
	if r.Mode == "" {
		r.Mode = "ai"
	}
	return json.Marshal(alias(r))
}

type ContextRequest struct {
	AgentID string  `json:"agent_id"`
	Query   string  `json:"query"`
	TopK    *int    `json:"top_k,omitempty"`
	Locale  *string `json:"locale,omitempty"`
}

type ContextItem struct {
	Type     string  `json:"type"`
	URL      *string `json:"url"`
	Title    *string `json:"title"`
	Filename *string `json:"filename"`
	Score    float64 `json:"score"`
}

type ContextResponse struct {
	Contexts []ContextItem `json:"contexts"`
}

func (r ContextResponse) MarshalJSON() ([]byte, error) {
	type alias ContextResponse
	if r.Contexts == nil {
		r.Contexts = []ContextItem{}
	}
	return json.Marshal(alias(r))
}

// ========== URL Management Schemas ==========

type URLCreateRequest struct {
	URLs []string `json:"urls"`
}

type URLItem struct {
	ID             int64        `json:"id"`
	URL            string       `json:"url"`
	NormalizedURL  string       `json:"normalized_url"`
	Status         string       `json:"status"`
	Title          *string      `json:"title"`
	LastFetchAt    NullFlexTime `json:"last_fetch_at"`
	IsIndexed      bool         `json:"is_indexed"`
	CreatedAt      FlexTime     `json:"created_at"`
	UpdatedAt      NullFlexTime `json:"updated_at"`
	IndexingStatus *string      `json:"indexing_status"`
	IndexingError  *string      `json:"indexing_error"`
	LastError      *string      `json:"last_error"`
}

type URLListResponse struct {
	URLs            []URLItem      `json:"urls"`
	Total           int            `json:"total"`
	Quota           map[string]int `json:"quota"`
	JobID           *string        `json:"job_id"`
	AutoFetchQueued bool           `json:"auto_fetch_queued"`
}

func (r URLListResponse) MarshalJSON() ([]byte, error) {
	type alias URLListResponse
	if r.URLs == nil {
		r.URLs = []URLItem{}
	}
	if r.Quota == nil {
		r.Quota = map[string]int{}
	}
	return json.Marshal(alias(r))
}

type URLRefetchRequest struct {
	URLIDs []int64 `json:"url_ids,omitempty"`
	Force  bool    `json:"force,omitempty"`
}

type URLRefetchResponse struct {
	JobID   string `json:"job_id"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type SiteCrawlRequest struct {
	URL      string `json:"url"`
	MaxDepth int    `json:"max_depth,omitempty"`
	MaxPages int    `json:"max_pages,omitempty"`
}

type SiteCrawlResponse struct {
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	Discovered int    `json:"discovered"`
	Created    int    `json:"created"`
	Message    string `json:"message"`
}

// ========== File Upload Schemas ==========

type FileItem struct {
	ID              string       `json:"id"`
	Filename        string       `json:"filename"`
	FileSize        *int64       `json:"file_size"`
	FileType        *string      `json:"file_type"`
	Status          string       `json:"status"`
	ErrorMessage    *string      `json:"error_message"`
	ErrorDetail     *string      `json:"error_detail"`
	ProcessingStage *string      `json:"processing_stage"`
	CreatedAt       FlexTime     `json:"created_at"`
	UpdatedAt       NullFlexTime `json:"updated_at"`
}

type FileListResponse struct {
	Files []FileItem     `json:"files"`
	Total int            `json:"total"`
	Quota map[string]int `json:"quota"`
}

func (r FileListResponse) MarshalJSON() ([]byte, error) {
	type alias FileListResponse
	if r.Files == nil {
		r.Files = []FileItem{}
	}
	if r.Quota == nil {
		r.Quota = map[string]int{}
	}
	return json.Marshal(alias(r))
}

type FileUploadResponse struct {
	Uploaded int        `json:"uploaded"`
	Failed   int        `json:"failed"`
	Files    []FileItem `json:"files"`
	Errors   []string   `json:"errors"`
}

func (r FileUploadResponse) MarshalJSON() ([]byte, error) {
	type alias FileUploadResponse
	if r.Files == nil {
		r.Files = []FileItem{}
	}
	if r.Errors == nil {
		r.Errors = []string{}
	}
	return json.Marshal(alias(r))
}

// ========== Knowledge Base Schemas ==========

type KbAgentRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type KbDetail struct {
	ID                 string      `json:"id"`
	Name               string      `json:"name"`
	WorkspaceID        *int64      `json:"workspace_id"`
	EmbeddingProvider  string      `json:"embedding_provider"`
	EmbeddingModel     string      `json:"embedding_model"`
	EmbeddingBaseURL   *string     `json:"embedding_base_url"`
	EmbeddingBatchSize int         `json:"embedding_batch_size"`
	EmbeddingDimension *int        `json:"embedding_dimension"`
	ChunkSize          int         `json:"chunk_size"`
	ChunkOverlap       int         `json:"chunk_overlap"`
	Status             string      `json:"status"`
	IsLocked           bool        `json:"is_locked"`
	ErrorMessage       *string     `json:"error_message"`
	DocumentCount      int         `json:"document_count"`
	ReadyDocumentCount int         `json:"ready_document_count"`
	TotalChunks        int         `json:"total_chunks"`
	BoundAgent         *KbAgentRef `json:"bound_agent"`
}

type KbListResponse struct {
	KnowledgeBases []KbDetail `json:"knowledge_bases"`
	Total          int        `json:"total"`
}

func (r KbListResponse) MarshalJSON() ([]byte, error) {
	type alias KbListResponse
	if r.KnowledgeBases == nil {
		r.KnowledgeBases = []KbDetail{}
	}
	return json.Marshal(alias(r))
}

type KbCreateRequest struct {
	ChunkSize          int     `json:"chunk_size,omitempty"`
	ChunkOverlap       int     `json:"chunk_overlap,omitempty"`
	Name               string  `json:"name"`
	EmbeddingProvider  string  `json:"embedding_provider,omitempty"`
	EmbeddingModel     string  `json:"embedding_model"`
	EmbeddingBaseURL   *string `json:"embedding_base_url,omitempty"`
	EmbeddingAPIKey    string  `json:"embedding_api_key,omitempty"`
	EmbeddingBatchSize int     `json:"embedding_batch_size,omitempty"`
}

type KbUpdateRequest struct {
	Name              *string `json:"name,omitempty"`
	ChunkSize         *int    `json:"chunk_size,omitempty"`
	ChunkOverlap      *int    `json:"chunk_overlap,omitempty"`
	EmbeddingProvider *string `json:"embedding_provider,omitempty"`
	EmbeddingModel    *string `json:"embedding_model,omitempty"`
	EmbeddingBaseURL  *string `json:"embedding_base_url,omitempty"`
	EmbeddingAPIKey   *string `json:"embedding_api_key,omitempty"`
}

type KbResetRequest struct {
	EmbeddingProvider  string  `json:"embedding_provider,omitempty"`
	EmbeddingModel     string  `json:"embedding_model"`
	EmbeddingBaseURL   *string `json:"embedding_base_url,omitempty"`
	EmbeddingAPIKey    *string `json:"embedding_api_key,omitempty"`
	EmbeddingBatchSize *int    `json:"embedding_batch_size,omitempty"`
}

type KbEmbeddingTestRequest struct {
	EmbeddingProvider string  `json:"embedding_provider,omitempty"`
	EmbeddingModel    string  `json:"embedding_model"`
	EmbeddingBaseURL  *string `json:"embedding_base_url,omitempty"`
	EmbeddingAPIKey   string  `json:"embedding_api_key,omitempty"`
}

type KbEmbeddingTestResponse struct {
	Success   bool   `json:"success"`
	Dimension *int   `json:"dimension"`
	Message   string `json:"message"`
}

type KbResetResponse struct {
	Status            string   `json:"status"`
	KBID              string   `json:"kb_id"`
	RequeuedDocuments int      `json:"requeued_documents"`
	DocIDs            []string `json:"doc_ids"`
}

func (r KbResetResponse) MarshalJSON() ([]byte, error) {
	type alias KbResetResponse
	if r.DocIDs == nil {
		r.DocIDs = []string{}
	}
	return json.Marshal(alias(r))
}

type KbDeleteResponse struct {
	Deleted bool `json:"deleted"`
}

type KbBindRequest struct {
	KBID *string `json:"kb_id"`
}

type KbBindResponse struct {
	Agent         AgentConfig `json:"agent"`
	KnowledgeBase *KbDetail   `json:"knowledge_base"`
}

// ========== Agent Management Schemas ==========

type AgentConfig struct {
	ID                   string           `json:"id"`
	WorkspaceID          *int64           `json:"workspace_id"`
	Name                 string           `json:"name"`
	Description          *string          `json:"description"`
	Avatar               *string          `json:"avatar"`
	SystemPrompt         string           `json:"system_prompt"`
	Model                string           `json:"model"`
	Temperature          float64          `json:"temperature"`
	MaxTokens            int              `json:"max_tokens"`
	APIKeySet            bool             `json:"api_key_set"`
	APIKeyMasked         *string          `json:"api_key_masked"`
	APIBase              *string          `json:"api_base"`
	ProviderType         *string          `json:"provider_type"`
	AzureEndpoint        *string          `json:"azure_endpoint"`
	AzureDeploymentName  *string          `json:"azure_deployment_name"`
	AzureAPIVersion      *string          `json:"azure_api_version"`
	AnthropicVersion     *string          `json:"anthropic_version"`
	GoogleProjectID      *string          `json:"google_project_id"`
	GoogleRegion         *string          `json:"google_region"`
	ProviderConfig       map[string]any   `json:"provider_config"`
	ConfigurationError   *string          `json:"configuration_error"`
	CrawlMaxDepth        int              `json:"crawl_max_depth"`
	CrawlMaxPages        int              `json:"crawl_max_pages"`
	TopK                 int              `json:"top_k"`
	SimilarityThreshold  float64          `json:"similarity_threshold"`
	EnableContext        bool             `json:"enable_context"`
	EnableAutoFetch      bool             `json:"enable_auto_fetch"`
	URLFetchIntervalDays int              `json:"url_fetch_interval_days"`
	RateLimitPerMinute   int              `json:"rate_limit_per_minute"`
	RestrictedReply      *string          `json:"restricted_reply"`
	LastErrorCode        *string          `json:"last_error_code"`
	LastErrorMessage     *string          `json:"last_error_message"`
	LastErrorAt          *string          `json:"last_error_at"`
	PersonaType          *string          `json:"persona_type"`
	WidgetTitle          *string          `json:"widget_title"`
	WidgetColor          *string          `json:"widget_color"`
	AllowedWidgetOrigins []string         `json:"allowed_widget_origins"`
	WelcomeMessage       *string          `json:"welcome_message"`
	HistoryDays          int              `json:"history_days"`
	IsActive             bool             `json:"is_active"`
	DeletedAt            NullFlexTime     `json:"deleted_at"`
	PurgeAfter           NullFlexTime     `json:"purge_after"`
	Status               *string          `json:"status"`
	URLCount             int              `json:"url_count"`
	FileCount            int              `json:"file_count"`
	ActiveSessionCount   int              `json:"active_session_count"`
	VisitorCount         int              `json:"visitor_count"`
	CreatedAt            FlexTime         `json:"created_at"`
	UpdatedAt            NullFlexTime     `json:"updated_at"`
	KBID                 *string          `json:"kb_id"`
	KBName               *string          `json:"kb_name"`
	KBStatus             *string          `json:"kb_status"`
	FixedFacts           *string          `json:"fixed_facts"`
	BusinessHours        map[string]any   `json:"business_hours"`
	AwayMessage          *string          `json:"away_message"`
	AIDisclosure         *string          `json:"ai_disclosure"`
	PrechatMode          string           `json:"prechat_mode"`
	FallbackMode         *string          `json:"fallback_mode"`
	ExcludedPaths        []string         `json:"excluded_paths"`
	DisplayMode          string           `json:"display_mode"`
	InlineContainer      *string          `json:"inline_container"`
	Starters             []map[string]any `json:"starters"`
	WidgetCards          []map[string]any `json:"widget_cards"`
	TrafficPercentage    int              `json:"traffic_percentage"`
	WebhookURL           *string          `json:"webhook_url"`
	WebhookSecretSet     bool             `json:"webhook_secret_set"`
	IdentitySecretSet    bool             `json:"identity_secret_set"`
}

func (r AgentConfig) MarshalJSON() ([]byte, error) {
	type alias AgentConfig
	if r.AllowedWidgetOrigins == nil {
		r.AllowedWidgetOrigins = []string{}
	}
	if r.ExcludedPaths == nil {
		r.ExcludedPaths = []string{}
	}
	if r.Starters == nil {
		r.Starters = []map[string]any{}
	}
	if r.WidgetCards == nil {
		r.WidgetCards = []map[string]any{}
	}
	if r.PrechatMode == "" {
		r.PrechatMode = "off"
	}
	if r.DisplayMode == "" {
		r.DisplayMode = "bubble"
	}
	return json.Marshal(alias(r))
}

type AgentUpdateRequest struct {
	Name                 *string          `json:"name,omitempty"`
	Description          *string          `json:"description,omitempty"`
	Avatar               *string          `json:"avatar,omitempty"`
	SystemPrompt         *string          `json:"system_prompt,omitempty"`
	Model                *string          `json:"model,omitempty"`
	Temperature          *float64         `json:"temperature,omitempty"`
	APIKey               *string          `json:"api_key,omitempty"`
	APIBase              *string          `json:"api_base,omitempty"`
	ProviderType         *string          `json:"provider_type,omitempty"`
	AzureEndpoint        *string          `json:"azure_endpoint,omitempty"`
	AzureDeploymentName  *string          `json:"azure_deployment_name,omitempty"`
	AzureAPIVersion      *string          `json:"azure_api_version,omitempty"`
	AnthropicVersion     *string          `json:"anthropic_version,omitempty"`
	GoogleProjectID      *string          `json:"google_project_id,omitempty"`
	GoogleRegion         *string          `json:"google_region,omitempty"`
	ProviderConfig       map[string]any   `json:"provider_config,omitempty"`
	CrawlMaxDepth        *int             `json:"crawl_max_depth,omitempty"`
	CrawlMaxPages        *int             `json:"crawl_max_pages,omitempty"`
	TopK                 *int             `json:"top_k,omitempty"`
	SimilarityThreshold  *float64         `json:"similarity_threshold,omitempty"`
	EnableContext        *bool            `json:"enable_context,omitempty"`
	EnableAutoFetch      *bool            `json:"enable_auto_fetch,omitempty"`
	URLFetchIntervalDays *int             `json:"url_fetch_interval_days,omitempty"`
	RateLimitPerMinute   *int             `json:"rate_limit_per_minute,omitempty"`
	RestrictedReply      *string          `json:"restricted_reply,omitempty"`
	PersonaType          *string          `json:"persona_type,omitempty"`
	WidgetTitle          *string          `json:"widget_title,omitempty"`
	WidgetColor          *string          `json:"widget_color,omitempty"`
	AllowedWidgetOrigins []string         `json:"allowed_widget_origins,omitempty"`
	WelcomeMessage       *string          `json:"welcome_message,omitempty"`
	HistoryDays          *int             `json:"history_days,omitempty"`
	FixedFacts           *string          `json:"fixed_facts,omitempty"`
	BusinessHours        map[string]any   `json:"business_hours,omitempty"`
	AwayMessage          *string          `json:"away_message,omitempty"`
	AIDisclosure         *string          `json:"ai_disclosure,omitempty"`
	PrechatMode          *string          `json:"prechat_mode,omitempty"`
	FallbackMode         *string          `json:"fallback_mode,omitempty"`
	ExcludedPaths        []string         `json:"excluded_paths,omitempty"`
	DisplayMode          *string          `json:"display_mode,omitempty"`
	InlineContainer      *string          `json:"inline_container,omitempty"`
	Starters             []map[string]any `json:"starters,omitempty"`
	WidgetCards          []map[string]any `json:"widget_cards,omitempty"`
	TrafficPercentage    *int             `json:"traffic_percentage,omitempty"`
	WebhookURL           *string          `json:"webhook_url,omitempty"`
	WebhookSecret        *string          `json:"webhook_secret,omitempty"`
	IdentitySecret       *string          `json:"identity_secret,omitempty"`
}

type AgentCreateRequest struct {
	Name           string  `json:"name"`
	Description    *string `json:"description,omitempty"`
	SystemPrompt   *string `json:"system_prompt,omitempty"`
	PersonaType    *string `json:"persona_type,omitempty"`
	WidgetTitle    *string `json:"widget_title,omitempty"`
	WelcomeMessage *string `json:"welcome_message,omitempty"`
}

type AgentListResponse struct {
	Agents []AgentConfig `json:"agents"`
	Total  int           `json:"total"`
}

func (r AgentListResponse) MarshalJSON() ([]byte, error) {
	type alias AgentListResponse
	if r.Agents == nil {
		r.Agents = []AgentConfig{}
	}
	return json.Marshal(alias(r))
}

type AgentMemberCreateRequest struct {
	Email    string  `json:"email"`
	Name     *string `json:"name,omitempty"`
	Password *string `json:"password,omitempty"`
	Role     string  `json:"role,omitempty"`
}

type AgentMemberItem struct {
	ID         int64  `json:"id"`
	Email      string `json:"email"`
	Name       string `json:"name"`
	IsActive   bool   `json:"is_active"`
	Role       string `json:"role"`
	MemberRole string `json:"member_role"`
}

type AgentMemberListResponse struct {
	Members []AgentMemberItem `json:"members"`
	Total   int               `json:"total"`
}

func (r AgentMemberListResponse) MarshalJSON() ([]byte, error) {
	type alias AgentMemberListResponse
	if r.Members == nil {
		r.Members = []AgentMemberItem{}
	}
	return json.Marshal(alias(r))
}

// ========== Index Management Schemas ==========

type IndexRebuildRequest struct {
	Force bool `json:"force,omitempty"`
}

type IndexRebuildResponse struct {
	JobID   string `json:"job_id"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type IndexStatusResponse struct {
	AgentID string         `json:"agent_id"`
	JobID   *string        `json:"job_id"`
	Status  string         `json:"status"`
	Result  map[string]any `json:"result"`
}

type IndexInfoResponse struct {
	AgentID      string `json:"agent_id"`
	URLsIndexed  int    `json:"urls_indexed"`
	FilesIndexed int    `json:"files_indexed"`
	IndexExists  bool   `json:"index_exists"`
	Status       string `json:"status"`
}

type URLCancelResponse struct {
	Cancelled int      `json:"cancelled"`
	TaskIDs   []string `json:"task_ids"`
	Message   string   `json:"message"`
}

func (r URLCancelResponse) MarshalJSON() ([]byte, error) {
	type alias URLCancelResponse
	if r.TaskIDs == nil {
		r.TaskIDs = []string{}
	}
	return json.Marshal(alias(r))
}

type KbIndexStatusResponse struct {
	KBID   string         `json:"kb_id"`
	JobID  *string        `json:"job_id"`
	Status string         `json:"status"`
	Result map[string]any `json:"result"`
}

// ========== Quota Schemas ==========

type QuotaInfo struct {
	MaxAgents       int     `json:"max_agents"`
	MaxURLs         int     `json:"max_urls"`
	MaxFiles        int     `json:"max_files"`
	MaxTotalTextMB  int     `json:"max_total_text_mb"`
	UsedAgents      int     `json:"used_agents"`
	UsedURLs        int     `json:"used_urls"`
	UsedFiles       int     `json:"used_files"`
	UsedTotalTextMB float64 `json:"used_total_text_mb"`
	RemainingURLs   int     `json:"remaining_urls"`
	RemainingFiles  int     `json:"remaining_files"`
}

// ========== Session Schemas ==========

type SessionListItem struct {
	ID             string       `json:"id"`
	SessionID      string       `json:"session_id"`
	VisitorID      *string      `json:"visitor_id"`
	VisitorCountry *string      `json:"visitor_country"`
	VisitorCity    *string      `json:"visitor_city"`
	Status         string       `json:"status"`
	Mode           string       `json:"mode"`
	ContactName    *string      `json:"contact_name"`
	ContactEmail   *string      `json:"contact_email"`
	HumanRepliedAt NullFlexTime `json:"human_replied_at"`
	MessageCount   int          `json:"message_count"`
	CreatedAt      FlexTime     `json:"created_at"`
	UpdatedAt      NullFlexTime `json:"updated_at"`
	LastMessage    *string      `json:"last_message"`
}

type SessionListResponse struct {
	Items []SessionListItem `json:"items"`
	Total int               `json:"total"`
}

func (r SessionListResponse) MarshalJSON() ([]byte, error) {
	type alias SessionListResponse
	if r.Items == nil {
		r.Items = []SessionListItem{}
	}
	return json.Marshal(alias(r))
}

// ========== Auth Schemas ==========

type AdminRegisterRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
}

type AdminLoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type AdminResponse struct {
	ID        int64    `json:"id"`
	Email     string   `json:"email"`
	Name      string   `json:"name"`
	IsActive  bool     `json:"is_active"`
	CreatedAt FlexTime `json:"created_at"`
}

type TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
}

// ========== Models List Schemas ==========

type ModelsListRequest struct {
	ProviderType string  `json:"provider_type"`
	APIKey       *string `json:"api_key,omitempty"`
	AgentID      *string `json:"agent_id,omitempty"`
}

type ModelsListResponse struct {
	Models []string `json:"models"`
}

func (r ModelsListResponse) MarshalJSON() ([]byte, error) {
	type alias ModelsListResponse
	if r.Models == nil {
		r.Models = []string{}
	}
	return json.Marshal(alias(r))
}

// ========== Sources Summary Schemas ==========

type SourcesURLSummary struct {
	Total       int     `json:"total"`
	Indexed     int     `json:"indexed"`
	Pending     int     `json:"pending"`
	TotalSizeKB float64 `json:"total_size_kb"`
}

type SourcesFileSummary struct {
	Total       int     `json:"total"`
	Ready       int     `json:"ready"`
	Processing  int     `json:"processing"`
	TotalSizeKB float64 `json:"total_size_kb"`
}

type SourcesSummaryResponse struct {
	URLs       SourcesURLSummary  `json:"urls"`
	Files      SourcesFileSummary `json:"files"`
	HasPending bool               `json:"has_pending"`
}

// ========== Curated Q&A + procedures (#39) ==========

type QaItemPayload struct {
	ID              string       `json:"id"`
	KBID            string       `json:"kb_id"`
	Question        string       `json:"question"`
	Answer          string       `json:"answer"`
	Enabled         bool         `json:"enabled"`
	Hits            int          `json:"hits"`
	LastHitAt       NullFlexTime `json:"last_hit_at"`
	Source          string       `json:"source"`
	SourceMessageID *int64       `json:"source_message_id"`
	Keywords        []string     `json:"keywords"`
	CreatedAt       NullFlexTime `json:"created_at"`
	UpdatedAt       NullFlexTime `json:"updated_at"`
}

func (r QaItemPayload) MarshalJSON() ([]byte, error) {
	type alias QaItemPayload
	if r.Keywords == nil {
		r.Keywords = []string{}
	}
	return json.Marshal(alias(r))
}

type QaItemListResponse struct {
	Items []QaItemPayload `json:"items"`
	Total int             `json:"total"`
}

func (r QaItemListResponse) MarshalJSON() ([]byte, error) {
	type alias QaItemListResponse
	if r.Items == nil {
		r.Items = []QaItemPayload{}
	}
	return json.Marshal(alias(r))
}

type QaItemCreateRequest struct {
	Question string   `json:"question"`
	Answer   string   `json:"answer"`
	Keywords []string `json:"keywords,omitempty"`
}

func (r QaItemCreateRequest) MarshalJSON() ([]byte, error) {
	type alias QaItemCreateRequest
	if r.Keywords == nil {
		r.Keywords = []string{}
	}
	return json.Marshal(alias(r))
}

type QaItemUpdateRequest struct {
	Question *string  `json:"question,omitempty"`
	Answer   *string  `json:"answer,omitempty"`
	Enabled  *bool    `json:"enabled,omitempty"`
	Keywords []string `json:"keywords,omitempty"`
}

type QaMatchRequest struct {
	Message string `json:"message"`
}

type QaMatchResponse struct {
	Matched         *QaItemPayload `json:"matched"`
	Score           *float64       `json:"score"`
	MatchedKeywords []string       `json:"matched_keywords"`
}

func (r QaMatchResponse) MarshalJSON() ([]byte, error) {
	type alias QaMatchResponse
	if r.MatchedKeywords == nil {
		r.MatchedKeywords = []string{}
	}
	return json.Marshal(alias(r))
}

type QaImportPair struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

type QaImportRequest struct {
	Items []QaImportPair `json:"items"`
}

func (r QaImportRequest) MarshalJSON() ([]byte, error) {
	type alias QaImportRequest
	if r.Items == nil {
		r.Items = []QaImportPair{}
	}
	return json.Marshal(alias(r))
}

type QaImportResponse struct {
	Created int `json:"created"`
	Skipped int `json:"skipped"`
}

type ReviseAnswerRequest struct {
	Answer string `json:"answer"`
}

type ReviseAnswerResponse struct {
	QAItem   QaItemPayload `json:"qa_item"`
	Replaced bool          `json:"replaced"`
}

type QaFromMessageResponse struct {
	QAItem QaItemPayload `json:"qa_item"`
}

type UnansweredItem struct {
	MessageID   int64        `json:"message_id"`
	SessionID   string       `json:"session_id"`
	Question    string       `json:"question"`
	Answer      string       `json:"answer"`
	Confidence  *float64     `json:"confidence"`
	CreatedAt   NullFlexTime `json:"created_at"`
	Occurrences int          `json:"occurrences"`
}

type UnansweredListResponse struct {
	Items []UnansweredItem `json:"items"`
	Total int              `json:"total"`
}

func (r UnansweredListResponse) MarshalJSON() ([]byte, error) {
	type alias UnansweredListResponse
	if r.Items == nil {
		r.Items = []UnansweredItem{}
	}
	return json.Marshal(alias(r))
}

type ProcedureStep struct {
	Text           string  `json:"text"`
	RequiresAction *string `json:"requires_action"`
}

type ProcedurePayload struct {
	ID        string          `json:"id"`
	AgentID   string          `json:"agent_id"`
	Name      string          `json:"name"`
	Steps     []ProcedureStep `json:"steps"`
	Enabled   bool            `json:"enabled"`
	CreatedAt NullFlexTime    `json:"created_at"`
	UpdatedAt NullFlexTime    `json:"updated_at"`
}

func (r ProcedurePayload) MarshalJSON() ([]byte, error) {
	type alias ProcedurePayload
	if r.Steps == nil {
		r.Steps = []ProcedureStep{}
	}
	return json.Marshal(alias(r))
}

type ProcedureListResponse struct {
	Items []ProcedurePayload `json:"items"`
	Total int                `json:"total"`
}

func (r ProcedureListResponse) MarshalJSON() ([]byte, error) {
	type alias ProcedureListResponse
	if r.Items == nil {
		r.Items = []ProcedurePayload{}
	}
	return json.Marshal(alias(r))
}

type ProcedureCreateRequest struct {
	Name    string          `json:"name"`
	Steps   []ProcedureStep `json:"steps"`
	Enabled bool            `json:"enabled"`
}

func (r ProcedureCreateRequest) MarshalJSON() ([]byte, error) {
	type alias ProcedureCreateRequest
	if r.Steps == nil {
		r.Steps = []ProcedureStep{}
	}
	return json.Marshal(alias(r))
}

type ProcedureUpdateRequest struct {
	Name    *string          `json:"name,omitempty"`
	Steps   *[]ProcedureStep `json:"steps,omitempty"`
	Enabled *bool            `json:"enabled,omitempty"`
}

type FixedFactsResponse struct {
	FixedFacts *string `json:"fixed_facts"`
}

type FixedFactsRequest struct {
	FixedFacts *string `json:"fixed_facts"`
}

// ========== Lead capture, transcript, feedback (#41) ==========

type LeadSubmitRequest struct {
	AgentID   string  `json:"agent_id"`
	SessionID *string `json:"session_id,omitempty"`
	Name      string  `json:"name"`
	Email     string  `json:"email"`
	Message   *string `json:"message,omitempty"`
	PageURL   *string `json:"page_url,omitempty"`
	Source    string  `json:"source,omitempty"`
}

type LeadPayload struct {
	ID          string       `json:"id"`
	AgentID     string       `json:"agent_id"`
	SessionID   *string      `json:"session_id"`
	Name        *string      `json:"name"`
	Email       *string      `json:"email"`
	Phone       *string      `json:"phone"`
	Message     *string      `json:"message"`
	Source      string       `json:"source"`
	PageURL     *string      `json:"page_url"`
	Contacted   bool         `json:"contacted"`
	ContactedAt NullFlexTime `json:"contacted_at"`
	CreatedAt   NullFlexTime `json:"created_at"`
	UpdatedAt   NullFlexTime `json:"updated_at"`
}

type LeadListResponse struct {
	Items       []LeadPayload `json:"items"`
	Total       int           `json:"total"`
	Uncontacted int           `json:"uncontacted"`
}

func (r LeadListResponse) MarshalJSON() ([]byte, error) {
	type alias LeadListResponse
	if r.Items == nil {
		r.Items = []LeadPayload{}
	}
	return json.Marshal(alias(r))
}

type LeadContactedRequest struct {
	Contacted bool `json:"contacted"`
}

type TranscriptEmailResponse struct {
	Success     bool         `json:"success"`
	Sent        bool         `json:"sent"`
	AlreadySent bool         `json:"already_sent"`
	Recipient   *string      `json:"recipient"`
	SentAt      NullFlexTime `json:"sent_at"`
	Message     *string      `json:"message"`
}

type MessageFeedbackRequest struct {
	Value int `json:"value"`
}

type MessageFeedbackPayload struct {
	MessageID          int64  `json:"message_id"`
	AssistantMessageID int64  `json:"assistant_message_id"`
	SessionID          string `json:"session_id"`
	Rating             int    `json:"rating"`
	Cleared            bool   `json:"cleared"`
}

// ========== Reply macros (#74) ==========

type MacroPayload struct {
	ID          string       `json:"id"`
	WorkspaceID *int64       `json:"workspace_id"`
	Name        string       `json:"name"`
	Body        string       `json:"body"`
	CreatedBy   *int64       `json:"created_by"`
	CreatedAt   NullFlexTime `json:"created_at"`
	UpdatedAt   NullFlexTime `json:"updated_at"`
}

type MacroCreateRequest struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

type MacroUpdateRequest struct {
	Name *string `json:"name,omitempty"`
	Body *string `json:"body,omitempty"`
}

type MacroListResponse struct {
	Items []MacroPayload `json:"items"`
	Total int            `json:"total"`
}

func (r MacroListResponse) MarshalJSON() ([]byte, error) {
	type alias MacroListResponse
	if r.Items == nil {
		r.Items = []MacroPayload{}
	}
	return json.Marshal(alias(r))
}

// ========== Visitor-initiated session end (#75) ==========

type SessionEndResponse struct {
	Success   bool    `json:"success"`
	SessionID string  `json:"session_id"`
	Status    string  `json:"status"`
	ClosedBy  *string `json:"closed_by"`
}

// ========== Analytics wire shapes (frontend api.ts) ==========

type AnalyticsTile struct {
	Value       float64  `json:"value"`
	Previous    float64  `json:"previous"`
	Delta       float64  `json:"delta"`
	DeltaPct    *float64 `json:"delta_pct"`
	DeltaKind   string   `json:"delta_kind"`
	WindowLabel string   `json:"window_label"`
}

type AnalyticsWindow struct {
	From         string `json:"from"`
	To           string `json:"to"`
	PreviousFrom string `json:"previous_from"`
	PreviousTo   string `json:"previous_to"`
	Days         int    `json:"days"`
	Label        string `json:"label"`
}

type AnalyticsFunnel struct {
	Opens            int     `json:"opens"`
	Conversations    int     `json:"conversations"`
	Leads            int     `json:"leads"`
	ConversationRate float64 `json:"conversation_rate"`
	LeadRate         float64 `json:"lead_rate"`
}

type OutcomeSplit struct {
	Resolved     int `json:"resolved"`
	Abandoned    int `json:"abandoned"`
	Escalated    int `json:"escalated"`
	NoAnswer     int `json:"no-answer"`
	Total        int `json:"total"`
	Classified   int `json:"classified"`
	Unclassified int `json:"unclassified"`
}

type TopUnansweredItem struct {
	Question    string       `json:"question"`
	Occurrences int          `json:"occurrences"`
	MessageID   *int64       `json:"message_id"`
	LastSeen    NullFlexTime `json:"last_seen"`
}

type AnalyticsOverview struct {
	Range         string                   `json:"range"`
	Window        AnalyticsWindow          `json:"window"`
	Tiles         map[string]AnalyticsTile `json:"tiles"`
	Funnel        AnalyticsFunnel          `json:"funnel"`
	OutcomeSplit  OutcomeSplit             `json:"outcome_split"`
	TopUnanswered []TopUnansweredItem      `json:"top_unanswered"`
}

func (r AnalyticsOverview) MarshalJSON() ([]byte, error) {
	type alias AnalyticsOverview
	if r.Tiles == nil {
		r.Tiles = map[string]AnalyticsTile{}
	}
	if r.TopUnanswered == nil {
		r.TopUnanswered = []TopUnansweredItem{}
	}
	return json.Marshal(alias(r))
}

type DeleteResult struct {
	Deleted bool   `json:"deleted"`
	ID      string `json:"id"`
}

type VisitorDeletionCounts struct {
	Sessions int `json:"sessions"`
	Messages int `json:"messages"`
	Leads    int `json:"leads"`
	Feedback int `json:"feedback"`
}

type VisitorDeletionResult struct {
	Success   bool                  `json:"success"`
	VisitorID string                `json:"visitor_id"`
	Deleted   VisitorDeletionCounts `json:"deleted"`
	Total     int                   `json:"total"`
}
