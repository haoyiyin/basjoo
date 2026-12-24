// Package config loads Basjoo's environment configuration with the same
// defaults and bootstrap behaviour as backend/config.py.
package config

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// InsecureSecretValues are rejected in place of a real SECRET_KEY.
var InsecureSecretValues = map[string]bool{
	"":                                     true,
	"change-me-in-production":              true,
	"your-secret-key-change-in-production": true,
	"dev-secret-key":                       true,
}

const (
	DefaultAgentIDFile              = "/app/data/.agent_id"
	DefaultSecretKeyFile            = "/app/data/.secret_key"
	DefaultEncryptionKeyFile        = "/app/data/.encryption_key"
	DefaultAgentMaxTokens           = 1024
	DefaultAgentSimilarityThreshold = 0.01
)

// Config is the runtime configuration. Field order mirrors backend/config.py
// (plus the Go-side deployment variables documented by the project).
type Config struct {
	// LLM / embedding providers
	DeepSeekAPIKey        string
	JinaAPIKey            string
	SiliconFlowAPIKey     string
	JinaEmbeddingAPIBase  string
	LocalEmbeddingBaseURL string
	LocalEmbeddingModel   string

	// Scraping / crawler
	CrawlerMode                  string
	ScraplingServiceURL          string
	ScrapingProvider             string
	CloudScrapingAPIURL          string
	CloudScrapingAPIKey          string
	ScrapingTimeoutSeconds       int
	ScrapingAgentConcurrency     int
	ScrapingWorkspaceConcurrency int
	ScrapingFallbackToCloud      bool

	// Database
	DatabaseURL   string
	VectorBackend string

	// Redis
	RedisURL          string
	RedisCacheTTL     int
	RedisRateLimitTTL int

	// Qdrant
	QdrantURL     string
	QdrantAPIKey  string
	QdrantTimeout float64

	// JWT / secrets
	SecretKey                     string
	SecretKeyFile                 string
	RequireSecretKey              bool
	DefaultAgentID                string
	AgentIDFile                   string
	CreateDefaultAgentOnBootstrap bool
	Algorithm                     string
	AccessTokenExpireMinutes      int

	// Encryption
	EncryptionKey     string
	EncryptionKeyFile string

	// LLM / embedding reliability
	LLMTestTimeoutSeconds    int
	LLMRetryAttempts         int
	LLMRetryBaseDelaySeconds float64
	LLMRetryMaxDelaySeconds  float64
	EmbeddingCacheMaxEntries int
	EmbeddingCacheTrimCount  int

	// CORS / public surface / SSRF
	AllowedOrigins        string
	AllowedMethods        string
	AllowedHeaders        string
	CORSAllowNullOrigin   bool
	SSRFProtectionEnabled bool
	PublicBaseURL         string
	TrustedProxyIPs       string

	// Application
	AppName             string
	AppPort             int
	HTTPSPort           int
	PublicHTTPSPort     int
	SSLDir              string
	ServerDomain        string
	DataDir             string
	ChatAttachmentsRoot string
	UploadsRoot         string

	// Rate limits
	DefaultRateLimit            int
	RateLimitPerMinute          int
	RateLimitBurstSize          int
	LoginRateLimitMaxAttempts   int
	LoginRateLimitWindowSeconds int

	// Logging / test mode
	LogLevel       string
	BasjooTestMode string

	// Transcript email / SMTP
	SMTPHost     string
	SMTPPort     int
	SMTPUser     string
	SMTPPassword string
	SMTPFrom     string
	SMTPUseTLS   bool
}

// Load reads configuration from the process environment and an optional ".env"
// in the current directory.
func Load() *Config {
	return LoadFromEnv(os.Getenv, ".env")
}

// LoadFromEnv builds a Config from the given getenv function and dotenv path.
// Process-environment values take precedence over entries in the .env file.
func LoadFromEnv(getenv func(string) string, dotenvPath string) *Config {
	fileValues := parseDotenv(dotenvPath)

	get := func(key, fallback string) string {
		if getenv != nil {
			if value := getenv(key); value != "" {
				return value
			}
		}
		if value, ok := fileValues[key]; ok {
			return value
		}
		return fallback
	}
	getRaw := func(key string) (string, bool) {
		if getenv != nil {
			if value := getenv(key); value != "" {
				return value, true
			}
		}
		value, ok := fileValues[key]
		return value, ok
	}

	cfg := &Config{
		DeepSeekAPIKey:        get("DEEPSEEK_API_KEY", ""),
		JinaAPIKey:            get("JINA_API_KEY", ""),
		SiliconFlowAPIKey:     get("SILICONFLOW_API_KEY", ""),
		JinaEmbeddingAPIBase:  get("JINA_EMBEDDING_API_BASE", "https://api.jina.ai/v1/embeddings"),
		LocalEmbeddingBaseURL: get("LOCAL_EMBEDDING_BASE_URL", "http://local-embed:80/v1"),
		LocalEmbeddingModel:   get("LOCAL_EMBEDDING_MODEL", "ibm-granite/granite-embedding-97m-multilingual-r2"),

		CrawlerMode:                  get("CRAWLER_MODE", "auto"),
		ScraplingServiceURL:          get("SCRAPLING_SERVICE_URL", ""),
		ScrapingProvider:             get("SCRAPING_PROVIDER", "local_scrapling"),
		CloudScrapingAPIURL:          get("CLOUD_SCRAPING_API_URL", ""),
		CloudScrapingAPIKey:          get("CLOUD_SCRAPING_API_KEY", ""),
		ScrapingTimeoutSeconds:       getInt(get, "SCRAPING_TIMEOUT_SECONDS", 60),
		ScrapingAgentConcurrency:     getInt(get, "SCRAPING_AGENT_CONCURRENCY", 2),
		ScrapingWorkspaceConcurrency: getInt(get, "SCRAPING_WORKSPACE_CONCURRENCY", 6),
		ScrapingFallbackToCloud:      parseBool(get("SCRAPING_FALLBACK_TO_CLOUD", "false"), false),

		DatabaseURL:   get("DATABASE_URL", "sqlite:///./data/basjoo.db"),
		VectorBackend: get("VECTOR_BACKEND", "sqlite"),

		RedisURL:          get("REDIS_URL", "redis://redis:6379/0"),
		RedisCacheTTL:     getInt(get, "REDIS_CACHE_TTL", 3600),
		RedisRateLimitTTL: getInt(get, "REDIS_RATE_LIMIT_TTL", 60),

		QdrantURL:     get("QDRANT_URL", "http://localhost:6333"),
		QdrantAPIKey:  get("QDRANT_API_KEY", ""),
		QdrantTimeout: getFloat(get, "QDRANT_TIMEOUT", 30.0),

		SecretKey:                     get("SECRET_KEY", ""),
		SecretKeyFile:                 get("SECRET_KEY_FILE", DefaultSecretKeyFile),
		RequireSecretKey:              parseBool(get("REQUIRE_SECRET_KEY", "false"), false),
		DefaultAgentID:                get("DEFAULT_AGENT_ID", ""),
		AgentIDFile:                   get("AGENT_ID_FILE", DefaultAgentIDFile),
		CreateDefaultAgentOnBootstrap: parseBool(get("CREATE_DEFAULT_AGENT_ON_BOOTSTRAP", "false"), false),
		Algorithm:                     get("ALGORITHM", "HS256"),
		AccessTokenExpireMinutes:      getInt(get, "ACCESS_TOKEN_EXPIRE_MINUTES", 1440),

		EncryptionKey:     get("ENCRYPTION_KEY", ""),
		EncryptionKeyFile: get("ENCRYPTION_KEY_FILE", DefaultEncryptionKeyFile),

		LLMTestTimeoutSeconds:    getInt(get, "LLM_TEST_TIMEOUT_SECONDS", 10),
		LLMRetryAttempts:         getInt(get, "LLM_RETRY_ATTEMPTS", 3),
		LLMRetryBaseDelaySeconds: getFloat(get, "LLM_RETRY_BASE_DELAY_SECONDS", 1.0),
		LLMRetryMaxDelaySeconds:  getFloat(get, "LLM_RETRY_MAX_DELAY_SECONDS", 8.0),
		EmbeddingCacheMaxEntries: getInt(get, "EMBEDDING_CACHE_MAX_ENTRIES", 1000),
		EmbeddingCacheTrimCount:  getInt(get, "EMBEDDING_CACHE_TRIM_COUNT", 200),

		AllowedOrigins:        get("ALLOWED_ORIGINS", "*"),
		AllowedMethods:        get("ALLOWED_METHODS", "GET,POST,PUT,DELETE,OPTIONS"),
		AllowedHeaders:        get("ALLOWED_HEADERS", "Content-Type,Authorization,X-Requested-With,Accept"),
		CORSAllowNullOrigin:   parseBool(get("CORS_ALLOW_NULL_ORIGIN", "false"), false),
		SSRFProtectionEnabled: parseBool(get("SSRF_PROTECTION_ENABLED", "false"), false),
		PublicBaseURL:         get("PUBLIC_BASE_URL", ""),
		TrustedProxyIPs:       get("TRUSTED_PROXY_IPS", ""),

		AppName:         get("APP_NAME", "Basjoo"),
		AppPort:         getInt(get, "APP_PORT", 8000),
		HTTPSPort:       getInt(get, "HTTPS_PORT", 0),
		PublicHTTPSPort: getInt(get, "PUBLIC_HTTPS_PORT", 0),
		SSLDir:          get("SSL_DIR", "/app/ssl"),
		ServerDomain:    get("SERVER_DOMAIN", ""),
		DataDir:         get("DATA_DIR", "/app/data"),

		DefaultRateLimit:            getInt(get, "DEFAULT_RATE_LIMIT", 100),
		RateLimitPerMinute:          getInt(get, "RATE_LIMIT_PER_MINUTE", 1000),
		RateLimitBurstSize:          getInt(get, "RATE_LIMIT_BURST_SIZE", 200),
		LoginRateLimitMaxAttempts:   getInt(get, "LOGIN_RATE_LIMIT_MAX_ATTEMPTS", 5),
		LoginRateLimitWindowSeconds: getInt(get, "LOGIN_RATE_LIMIT_WINDOW_SECONDS", 300),

		LogLevel:       get("LOG_LEVEL", "INFO"),
		BasjooTestMode: get("BASJOO_TEST_MODE", ""),

		SMTPHost:     get("SMTP_HOST", ""),
		SMTPPort:     getInt(get, "SMTP_PORT", 587),
		SMTPUser:     get("SMTP_USER", ""),
		SMTPPassword: get("SMTP_PASSWORD", ""),
		SMTPFrom:     get("SMTP_FROM", ""),
		SMTPUseTLS:   parseBool(get("SMTP_USE_TLS", "true"), true),
	}

	// Derived paths default under DATA_DIR unless explicitly configured.
	dataDir := strings.TrimSpace(cfg.DataDir)
	if dataDir == "" {
		dataDir = "/app/data"
		cfg.DataDir = dataDir
	}
	if value, ok := getRaw("CHAT_ATTACHMENTS_ROOT"); !ok || strings.TrimSpace(value) == "" {
		cfg.ChatAttachmentsRoot = filepath.Join(dataDir, "chat_attachments")
	} else {
		cfg.ChatAttachmentsRoot = value
	}
	if value, ok := getRaw("UPLOADS_ROOT"); !ok || strings.TrimSpace(value) == "" {
		cfg.UploadsRoot = filepath.Join(dataDir, "uploads")
	} else {
		cfg.UploadsRoot = value
	}

	// Normalisation matching Settings.model_post_init.
	cfg.SecretKeyFile = strings.TrimSpace(cfg.SecretKeyFile)
	if cfg.SecretKeyFile == "" {
		cfg.SecretKeyFile = DefaultSecretKeyFile
	}
	cfg.AgentIDFile = strings.TrimSpace(cfg.AgentIDFile)
	if cfg.AgentIDFile == "" {
		cfg.AgentIDFile = DefaultAgentIDFile
	}
	if strings.TrimSpace(cfg.AllowedOrigins) == "" {
		cfg.AllowedOrigins = ""
	}
	if strings.TrimSpace(cfg.AllowedMethods) == "" {
		cfg.AllowedMethods = "GET,POST,PUT,DELETE,OPTIONS"
	}
	if strings.TrimSpace(cfg.AllowedHeaders) == "" {
		cfg.AllowedHeaders = "Content-Type,Authorization,X-Requested-With,Accept"
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")

	// Secret bootstrap.
	if isMissingOrInsecureSecret(cfg.SecretKey) {
		resolved := loadSecretKeyFromFile(cfg.SecretKeyFile)
		if resolved == "" {
			resolved = generateAndSaveSecretKey(cfg.SecretKeyFile)
		}
		cfg.SecretKey = resolved
	}

	// Agent ID bootstrap.
	resolvedAgentID := strings.TrimSpace(cfg.DefaultAgentID)
	if resolvedAgentID != "" && !isValidAgentID(resolvedAgentID) {
		resolvedAgentID = ""
	}
	if resolvedAgentID != "" {
		_ = saveAgentID(cfg.AgentIDFile, resolvedAgentID)
	} else {
		fileAgentID := loadAgentIDFromFile(cfg.AgentIDFile)
		if fileAgentID != "" {
			resolvedAgentID = fileAgentID
		} else {
			resolvedAgentID = generateAndSaveAgentID(cfg.AgentIDFile)
		}
	}
	cfg.DefaultAgentID = resolvedAgentID

	return cfg
}

func parseDotenv(path string) map[string]string {
	values := make(map[string]string)
	if path == "" {
		return values
	}
	f, err := os.Open(path)
	if err != nil {
		return values
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key == "" {
			continue
		}
		value := strings.TrimSpace(line[eq+1:])
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') ||
				(value[0] == '\'' && value[len(value)-1] == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		values[key] = value
	}
	return values
}

func getInt(get func(string, string) string, key string, fallback int) int {
	raw := strings.TrimSpace(get(key, ""))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func getFloat(get func(string, string) string, key string, fallback float64) float64 {
	raw := strings.TrimSpace(get(key, ""))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return value
}

func parseBool(raw string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "t", "yes", "y", "on":
		return true
	case "0", "false", "f", "no", "n", "off":
		return false
	default:
		return fallback
	}
}

func isMissingOrInsecureSecret(value string) bool {
	normalized := strings.TrimSpace(value)
	return InsecureSecretValues[normalized]
}

func loadSecretKeyFromFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func generateAndSaveSecretKey(path string) string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return base64.RawURLEncoding.EncodeToString(buf)
	}
	secret := base64.RawURLEncoding.EncodeToString(buf)
	_ = persistSecretFile(path, secret, 0o600)
	return secret
}

func persistSecretFile(path, value string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(value), mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// IsValidAgentID reports whether value matches agt_<12 lowercase hex chars>.
func IsValidAgentID(value string) bool {
	return isValidAgentID(value)
}

func isValidAgentID(value string) bool {
	normalized := strings.TrimSpace(value)
	if !strings.HasPrefix(normalized, "agt_") {
		return false
	}
	suffix := normalized[4:]
	if len(suffix) != 12 {
		return false
	}
	for _, char := range suffix {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f')) {
			return false
		}
	}
	return true
}

func loadAgentIDFromFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(data))
	if !isValidAgentID(id) {
		return ""
	}
	return id
}

func saveAgentID(path, agentID string) error {
	return persistSecretFile(path, agentID, 0o600)
}

func generateAndSaveAgentID(path string) string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		buf = []byte{0, 0, 0, 0, 0, 0}
	}
	agentID := "agt_" + hex.EncodeToString(buf)
	_ = saveAgentID(path, agentID)
	return agentID
}

// SQLitePath extracts the filesystem path from DATABASE_URL. It accepts
// sqlite:////abs/path, sqlite:///./rel/path, sqlite:///:memory: and plain
// paths. Query strings (e.g. ?cache=shared) are stripped.
func (c *Config) SQLitePath() string {
	return ParseSQLitePath(c.DatabaseURL)
}

// SQLitePath is the package-level form of Config.SQLitePath.
func SQLitePath(databaseURL string) string {
	return ParseSQLitePath(databaseURL)
}

// ParseSQLitePath extracts a SQLite path or :memory: from a database URL.
func ParseSQLitePath(databaseURL string) string {
	raw := strings.TrimSpace(databaseURL)
	if raw == "" {
		return ""
	}
	for _, prefix := range []string{"sqlite+aiosqlite:///", "sqlite:///"} {
		if strings.HasPrefix(raw, prefix) {
			rest := raw[len(prefix):]
			if idx := strings.IndexByte(rest, '?'); idx >= 0 {
				rest = rest[:idx]
			}
			return rest
		}
	}
	if strings.HasPrefix(raw, "sqlite://") {
		rest := strings.TrimPrefix(raw, "sqlite://")
		if idx := strings.IndexByte(rest, '?'); idx >= 0 {
			rest = rest[:idx]
		}
		return rest
	}
	return raw
}

// TrustedProxyIPsList returns the comma-separated trusted proxy entries.
func (c *Config) TrustedProxyIPsList() []string {
	return splitCSV(c.TrustedProxyIPs)
}

// CORSOriginsList returns the comma-separated CORS origins.
func (c *Config) CORSOriginsList() []string {
	return splitCSV(c.AllowedOrigins)
}

// CORSMethodsList returns the configured HTTP methods with the Python fallback.
func (c *Config) CORSMethodsList() []string {
	methods := splitCSV(c.AllowedMethods)
	if len(methods) == 0 {
		return []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"}
	}
	return methods
}

// CORSHeadersList returns the configured HTTP headers with the Python fallback.
func (c *Config) CORSHeadersList() []string {
	headers := splitCSV(c.AllowedHeaders)
	if len(headers) == 0 {
		return []string{"Content-Type", "Authorization", "X-Requested-With", "Accept"}
	}
	return headers
}

// IsTestMode reports whether BASJOO_TEST_MODE marks a test run.
func (c *Config) IsTestMode() bool {
	return parseBool(c.BasjooTestMode, false)
}

func splitCSV(raw string) []string {
	out := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
