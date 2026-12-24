package config

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	bootstrapDefaultValues = []struct{ Key, Value string }{
		{"ALLOWED_ORIGINS", "*"},
		{"ALLOWED_METHODS", "GET,POST,PUT,DELETE,OPTIONS"},
		{"ALLOWED_HEADERS", "Content-Type,Authorization,X-Requested-With,Accept"},
		{"SECRET_KEY_FILE", "/app/data/.secret_key"},
		{"ENCRYPTION_KEY_FILE", "/app/data/.encryption_key"},
	}
	bootstrapOverrideKeys = map[string]bool{
		"ALLOWED_ORIGINS": true,
		"ALLOWED_HEADERS": true,
	}
)

func envLinePattern(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `=(.*)$`)
}

func getEnvValue(text, key string) (string, bool) {
	matches := envLinePattern(key).FindStringSubmatch(text)
	if matches == nil {
		return "", false
	}
	return strings.TrimSpace(matches[1]), true
}

func upsertEnvValue(text, key, value string) string {
	line := key + "=" + value
	re := envLinePattern(key)
	loc := re.FindStringIndex(text)
	if loc != nil {
		return text[:loc[0]] + line + text[loc[1]:]
	}
	suffix := ""
	if text != "" && !strings.HasSuffix(text, "\n") {
		suffix = "\n"
	}
	return text + suffix + line + "\n"
}

func shouldGenerateSecret(value string, present bool) bool {
	if !present {
		return true
	}
	return isMissingOrInsecureSecret(value)
}

// EnsureProjectEnvFile mirrors backend/env_bootstrap.py: it reads .env (or
// .env.example as a template), fills missing defaults, forces permissive CORS
// values, generates missing SECRET_KEY / ENCRYPTION_KEY values and writes the
// result to <projectRoot>/.env. It returns the path written.
func EnsureProjectEnvFile(projectRoot string) (string, error) {
	root := projectRoot
	if root == "" {
		root = "."
	}
	envPath := filepath.Join(root, ".env")
	templatePath := filepath.Join(root, ".env.example")

	envText := ""
	if data, err := os.ReadFile(envPath); err == nil {
		envText = string(data)
	} else if data, err := os.ReadFile(templatePath); err == nil {
		envText = string(data)
	}

	for _, item := range bootstrapDefaultValues {
		current, present := getEnvValue(envText, item.Key)
		if bootstrapOverrideKeys[item.Key] || !present || strings.TrimSpace(current) == "" {
			envText = upsertEnvValue(envText, item.Key, item.Value)
		}
	}

	secretValue, secretPresent := getEnvValue(envText, "SECRET_KEY")
	if shouldGenerateSecret(secretValue, secretPresent) {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		envText = upsertEnvValue(envText, "SECRET_KEY", base64.RawURLEncoding.EncodeToString(buf))
	}

	encValue, encPresent := getEnvValue(envText, "ENCRYPTION_KEY")
	if shouldGenerateSecret(encValue, encPresent) {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		envText = upsertEnvValue(envText, "ENCRYPTION_KEY", base64.URLEncoding.EncodeToString(buf))
	}

	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(envPath, []byte(envText), 0o644); err != nil {
		return "", err
	}
	return envPath, nil
}
