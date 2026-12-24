// Package models holds shared constants, SQLite entity structs, JSON DTOs and
// normalisation helpers matching the Python backend.
package models

// Body size limits (backend/constants.py).
const (
	DefaultBodySizeLimit = 10 * 1024 * 1024
	MaxFileSize          = 20 * 1024 * 1024
	MaxFilesPerUpload    = 5
	MultipartOverhead    = 5 * 1024 * 1024
	FileUploadBodyLimit  = MaxFilesPerUpload*MaxFileSize + MultipartOverhead
)

// Widget defaults. The single source of truth is frontend-nextjs/src/index.css
// (--color-accent-primary, hsl(48 96% 49%) == #F9CA02).
const DefaultWidgetColor = "#F9CA02"

// Message and attachment contracts.
const (
	MaxMessageLength         = 1000
	AttachmentMaxFiles       = 5
	AttachmentMaxFileBytes   = 5 * 1024 * 1024
	MaxAttachmentPromptChars = 10000
)

// Lead capture caps.
const (
	LeadNameMaxLength    = 100
	LeadMessageMaxLength = 2000
	LeadEmailMaxLength   = 255
)

// Reply macro caps (#74).
const (
	MacroNameMaxLength = 200
	MacroBodyMaxLength = 2500
)

// Agent defaults / validation.
const (
	DefaultAgentMaxTokens           = 1024
	DefaultAgentSimilarityThreshold = 0.01
	MaxTokensUpperBound             = 4096
	AgentNameMaxDisplayWidth        = 12
	MaxTopK                         = 20
	MaxCrawlMaxDepth                = 5
	MaxCrawlMaxPages                = 500
	MaxHistoryDays                  = 365
	MaxWidgetTitleLength            = 100
	MaxWidgetColorLength            = 20
	MaxAIDisclosureLength           = 500
	MaxWebhookURLLength             = 1000
	MaxContextChars                 = 4000
	MaxPageContextChars             = 2000
	MaxFixedFactPassages            = 6
	MaxQAQuestionIDLength           = 36
	MaxQAKeywords                   = 20
	MaxQAKeywordLength              = 40
	MinQAKeywordLength              = 2
	UnansweredMinQuestionChars      = 15
	LowConfidenceThreshold          = 0.5
	StreamFirstTokenTimeoutSeconds  = 15.0
	StreamMaxDurationSeconds        = 300.0
	WebhookMaxAttempts              = 3
	TranscriptMaxMessages           = 500
	ProcessingErrorMessageMaxLength = 500
	MaxUploadFilenameLength         = 200
	MaxQaQuestionLength             = 0 // no fixed upper cap; kept for clarity
	PROBEERRORMAXLENGTH             = 300
)

// Default reply sentences (services/answer_quality.py).
const (
	DefaultRestrictedReply  = "抱歉，当前服务繁忙，请稍后再试。"
	DefaultEmptyAnswerReply = "抱歉，我暂时无法回答这个问题，请换个方式提问。"
	DefaultRateLimitReply   = "抱歉，当前服务受限，请稍后再试。"
)

// Default agent prompt text.
const DefaultSystemPrompt = "You are a helpful customer service assistant."

// File upload constants (backend/constants.py).
var AllowedExtensions = map[string]bool{
	"txt":  true,
	"md":   true,
	"html": true,
	"pdf":  true,
	"docx": true,
	"xlsx": true,
}

// Attachment extensions (#71): documents plus raster images.
var ImageExtensions = map[string]bool{
	"png":  true,
	"jpg":  true,
	"jpeg": true,
}

var AllowedAttachmentExtensions = map[string]bool{
	"txt":  true,
	"md":   true,
	"html": true,
	"pdf":  true,
	"docx": true,
	"xlsx": true,
	"png":  true,
	"jpg":  true,
	"jpeg": true,
}

var ExtToMime = map[string]string{
	"txt":  "text/plain",
	"md":   "text/markdown",
	"html": "text/html",
	"pdf":  "application/pdf",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
}

// ValidAdminRoles mirrors VALID_ADMIN_ROLES in backend/api/endpoints/auth.py.
var ValidAdminRoles = map[string]bool{
	"super_admin": true,
	"admin":       true,
	"support":     true,
}

// EmbeddingProviders mirrors EMBEDDING_PROVIDERS in backend/api/v1/schemas.py.
var EmbeddingProviders = []string{"jina", "siliconflow", "custom", "local"}

// ProviderTypes lists the supported LLM provider values.
var ProviderTypes = []string{
	"openai",
	"openai_native",
	"google",
	"anthropic",
	"xai",
	"openrouter",
	"zai",
	"deepseek",
	"volcengine",
	"moonshot",
	"aliyun_bailian",
	"siliconflow",
	"tencentcloud",
}

// Fallback modes (#60).
var FallbackModes = []string{"off", "keyword"}

// Prechat modes (#73).
var PrechatModes = []string{"off", "optional", "required"}

// Display modes (#40).
var DisplayModes = []string{"bubble", "inline", "iframe"}

// Lead sources.
var LeadSources = []string{"offline-form", "prechat", "trigger", "manual"}

// Default embedding provider base URLs.
var ProviderDefaultBaseURLs = map[string]string{
	"jina":        "https://api.jina.ai/v1",
	"siliconflow": "https://api.siliconflow.cn/v1",
}

// Default model per provider (services/llm_service.py).
var ProviderDefaultModels = map[string]string{
	"openai":         "gpt-6.1-sol",
	"openai_native":  "gpt-6.1-sol",
	"google":         "gemini-3.8-flash",
	"anthropic":      "claude-sonnet-5-5",
	"xai":            "grok-4.7",
	"openrouter":     "openai/gpt-6.1-sol",
	"zai":            "glm-5.3",
	"deepseek":       "deepseek-v4-flash",
	"volcengine":     "doubao-seed-2-1-pro-260628",
	"moonshot":       "kimi-k3",
	"aliyun_bailian": "qwen3.8-flash",
	"tencentcloud":   "hy3",
	"siliconflow":    "deepseek-ai/DeepSeek-V4-Flash",
}

// Default widget copy.
const (
	DefaultWidgetTitle    = "AI 客服"
	DefaultWelcomeMessage = "您好！我是Basjoo助手，有什么可以帮您的吗？"
)
