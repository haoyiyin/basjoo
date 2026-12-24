package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFromEnvDefaultsAndBootstrap(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "secret")
	agentFile := filepath.Join(dir, "agent")
	env := map[string]string{
		"SECRET_KEY":       "a-valid-secret",
		"SECRET_KEY_FILE":  secretFile,
		"DEFAULT_AGENT_ID": "agt_0123456789ab",
		"AGENT_ID_FILE":    agentFile,
		"DATA_DIR":         dir,
	}
	cfg := LoadFromEnv(func(k string) string { return env[k] }, "")

	if cfg.DatabaseURL != "sqlite:///./data/basjoo.db" {
		t.Fatalf("DatabaseURL = %q", cfg.DatabaseURL)
	}
	if cfg.VectorBackend != "sqlite" {
		t.Fatalf("VectorBackend = %q", cfg.VectorBackend)
	}
	if cfg.QdrantURL != "http://localhost:6333" || cfg.QdrantTimeout != 30.0 {
		t.Fatalf("qdrant defaults wrong: %+v", cfg)
	}
	if cfg.CrawlerMode != "auto" || cfg.ScrapingTimeoutSeconds != 60 {
		t.Fatalf("crawler defaults wrong: %+v", cfg)
	}
	if cfg.SecretKey != "a-valid-secret" {
		t.Fatalf("SecretKey = %q", cfg.SecretKey)
	}
	if cfg.DefaultAgentID != "agt_0123456789ab" {
		t.Fatalf("DefaultAgentID = %q", cfg.DefaultAgentID)
	}
	if cfg.ChatAttachmentsRoot != filepath.Join(dir, "chat_attachments") {
		t.Fatalf("ChatAttachmentsRoot = %q", cfg.ChatAttachmentsRoot)
	}
	if cfg.UploadsRoot != filepath.Join(dir, "uploads") {
		t.Fatalf("UploadsRoot = %q", cfg.UploadsRoot)
	}
	if cfg.SMTPPort != 587 || !cfg.SMTPUseTLS {
		t.Fatalf("smtp defaults wrong: port=%d tls=%v", cfg.SMTPPort, cfg.SMTPUseTLS)
	}
	if cfg.LogLevel != "INFO" || cfg.IsTestMode() {
		t.Fatalf("log/test defaults wrong: %q %v", cfg.LogLevel, cfg.IsTestMode())
	}
	// A valid DEFAULT_AGENT_ID is persisted to the configured file.
	data, err := os.ReadFile(agentFile)
	if err != nil || string(data) != "agt_0123456789ab" {
		t.Fatalf("agent id file = %q, %v", string(data), err)
	}
}

func TestDotenvAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	dotenv := filepath.Join(dir, ".env")
	content := "# comment\nDATABASE_URL=\"sqlite:////tmp/x.db\"\nALLOWED_ORIGINS=http://from-file\nPUBLIC_BASE_URL=https://example.com///\nSECRET_KEY=from-file\n"
	if err := os.WriteFile(dotenv, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(dir, ".secret_key")
	agentFile := filepath.Join(dir, ".agent_id")
	env := map[string]string{
		"ALLOWED_ORIGINS":  "http://from-env",
		"SECRET_KEY_FILE":  secretFile,
		"AGENT_ID_FILE":    agentFile,
		"SECRET_KEY":       "from-env-secret",
		"DEFAULT_AGENT_ID": "agt_0123456789ab",
	}
	cfg := LoadFromEnv(func(k string) string { return env[k] }, dotenv)

	if cfg.DatabaseURL != "sqlite:////tmp/x.db" {
		t.Fatalf("dotenv value not applied: %q", cfg.DatabaseURL)
	}
	if cfg.AllowedOrigins != "http://from-env" {
		t.Fatalf("env should win over dotenv: %q", cfg.AllowedOrigins)
	}
	if cfg.SecretKey != "from-env-secret" {
		t.Fatalf("secret env should win: %q", cfg.SecretKey)
	}
	if cfg.PublicBaseURL != "https://example.com" {
		t.Fatalf("trailing slash not stripped: %q", cfg.PublicBaseURL)
	}
	if got := cfg.CORSOriginsList(); len(got) != 1 || got[0] != "http://from-env" {
		t.Fatalf("CORSOriginsList = %#v", got)
	}
	if got := cfg.TrustedProxyIPsList(); len(got) != 0 {
		t.Fatalf("TrustedProxyIPsList = %#v", got)
	}
	if got := cfg.CORSMethodsList(); len(got) != 5 {
		t.Fatalf("CORSMethodsList = %#v", got)
	}
}

func TestSecretAndAgentBootstrapFromFiles(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, ".secret_key")
	agentFile := filepath.Join(dir, ".agent_id")
	env := map[string]string{
		"SECRET_KEY":      "change-me-in-production",
		"SECRET_KEY_FILE": secretFile,
		"AGENT_ID_FILE":   agentFile,
		"DATA_DIR":        dir,
	}
	cfg := LoadFromEnv(func(k string) string { return env[k] }, "")
	if cfg.SecretKey == "" || cfg.SecretKey == "change-me-in-production" {
		t.Fatalf("insecure secret accepted: %q", cfg.SecretKey)
	}
	info, err := os.Stat(secretFile)
	if err != nil {
		t.Fatalf("secret file not written: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret file mode = %o", info.Mode().Perm())
	}
	if !IsValidAgentID(cfg.DefaultAgentID) {
		t.Fatalf("generated agent id invalid: %q", cfg.DefaultAgentID)
	}
	// Second load reuses persisted values.
	cfg2 := LoadFromEnv(func(k string) string { return env[k] }, "")
	if cfg2.SecretKey != cfg.SecretKey {
		t.Fatalf("secret not reused: %q != %q", cfg2.SecretKey, cfg.SecretKey)
	}
	if cfg2.DefaultAgentID != cfg.DefaultAgentID {
		t.Fatalf("agent id not reused: %q != %q", cfg2.DefaultAgentID, cfg.DefaultAgentID)
	}
}

func TestInvalidAgentIDIgnored(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{
		"SECRET_KEY":       "valid-secret",
		"SECRET_KEY_FILE":  filepath.Join(dir, "s"),
		"AGENT_ID_FILE":    filepath.Join(dir, "a"),
		"DEFAULT_AGENT_ID": "agt_NOTVALID",
	}
	cfg := LoadFromEnv(func(k string) string { return env[k] }, "")
	if cfg.DefaultAgentID == "agt_NOTVALID" || !IsValidAgentID(cfg.DefaultAgentID) {
		t.Fatalf("invalid agent id not replaced: %q", cfg.DefaultAgentID)
	}
}

func TestSQLitePath(t *testing.T) {
	cases := map[string]string{
		"sqlite:////abs/path/db.sqlite":      "/abs/path/db.sqlite",
		"sqlite:///./routeable.db":           "./routeable.db",
		"sqlite:///:memory:":                 ":memory:",
		"sqlite:///rel/test.db?cache=shared": "rel/test.db",
		"sqlite+aiosqlite:///x.db":           "x.db",
		"/plain/path.db":                     "/plain/path.db",
	}
	for input, want := range cases {
		cfg := &Config{DatabaseURL: input}
		if got := cfg.SQLitePath(); got != want {
			t.Errorf("SQLitePath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestEnsureProjectEnvFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env.example"),
		[]byte("SECRET_KEY=\nALLOWED_ORIGINS=\nALLOWED_METHODS=PATCH\nALLOWED_HEADERS=Content-Type,Authorization\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, err := EnsureProjectEnvFile(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		"ALLOWED_ORIGINS=*",
		"ALLOWED_HEADERS=Content-Type,Authorization,X-Requested-With,Accept",
		"ALLOWED_METHODS=PATCH",
		"SECRET_KEY=",
		"ENCRYPTION_KEY=",
		"SECRET_KEY_FILE=/app/data/.secret_key",
		"ENCRYPTION_KEY_FILE=/app/data/.encryption_key",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "SECRET_KEY=\n") {
		t.Errorf("SECRET_KEY not generated:\n%s", text)
	}
	// ENCRYPTION_KEY should be a 44-char padded URL-safe key.
	get := func(key string) string {
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, key+"=") {
				return strings.TrimPrefix(line, key+"=")
			}
		}
		return ""
	}
	if len(strings.TrimSpace(get("ENCRYPTION_KEY"))) != 44 {
		t.Errorf("ENCRYPTION_KEY length = %d", len(strings.TrimSpace(get("ENCRYPTION_KEY"))))
	}
	// Second run is idempotent for the generated secrets.
	path2, err := EnsureProjectEnvFile(root)
	if err != nil || path2 != path {
		t.Fatalf("second run: %q %v", path2, err)
	}
	data2, _ := os.ReadFile(path)
	if string(data2) != text {
		t.Errorf("EnsureProjectEnvFile not idempotent")
	}
}
