package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/web"
)

func repositoryRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "widget", "src", "theme.ts")); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("could not locate repository root")
	return ""
}

func readRepoFile(t *testing.T, root, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return data
}

func TestMessageLengthContract(t *testing.T) {
	if models.MaxMessageLength != 1000 {
		t.Fatalf("models.MaxMessageLength = %d, want 1000", models.MaxMessageLength)
	}
	root := repositoryRoot(t)

	widgetSource := string(readRepoFile(t, root, "widget/src/BasjooWidget.tsx"))
	if !strings.Contains(widgetSource, "export const MAX_MESSAGE_LENGTH = 1000") {
		t.Fatal("widget/src/BasjooWidget.tsx must export MAX_MESSAGE_LENGTH = 1000")
	}
	if strings.Contains(widgetSource, `maxlength="2000"`) {
		t.Fatal(`widget/src/BasjooWidget.tsx still advertises maxlength="2000"`)
	}
	if strings.Contains(widgetSource, "message.length > 2000") {
		t.Fatal("widget/src/BasjooWidget.tsx still guards with message.length > 2000")
	}

	limitsSource := string(readRepoFile(t, root, "frontend-nextjs/src/lib/limits.ts"))
	if !strings.Contains(limitsSource, "export const MAX_MESSAGE_LENGTH = 1000") {
		t.Fatal("frontend-nextjs/src/lib/limits.ts must export MAX_MESSAGE_LENGTH = 1000")
	}

	playgroundSource := string(readRepoFile(t, root, "frontend-nextjs/src/views/Playground.tsx"))
	if !strings.Contains(playgroundSource, "import { MAX_MESSAGE_LENGTH }") {
		t.Fatal("Playground.tsx must import MAX_MESSAGE_LENGTH")
	}
	if !strings.Contains(playgroundSource, "MAX_MESSAGE_LENGTH") {
		t.Fatal("Playground.tsx must use MAX_MESSAGE_LENGTH")
	}
	tooLongAt := strings.Index(playgroundSource, "string_too_long")
	apiErrorAt := strings.Index(playgroundSource, "errors.aiApiError")
	if tooLongAt < 0 {
		t.Fatal("Playground.tsx must handle string_too_long")
	}
	if apiErrorAt < 0 {
		t.Fatal("Playground.tsx must still map errors.aiApiError")
	}
	if tooLongAt >= apiErrorAt {
		t.Fatal("string_too_long must be handled before errors.aiApiError")
	}

	authSource := string(readRepoFile(t, root, "frontend-nextjs/src/context/AuthContext.tsx"))
	if !strings.Contains(authSource, `"Accept-Language"`) {
		t.Fatal("AuthContext.tsx must send Accept-Language")
	}
	if !strings.Contains(authSource, "localeHeaders()") {
		t.Fatal("AuthContext.tsx must build locale headers with localeHeaders()")
	}
	for _, endpoint := range []string{"/api/admin/login", "/api/admin/register"} {
		at := strings.Index(authSource, endpoint)
		if at < 0 {
			t.Fatalf("AuthContext.tsx missing %s", endpoint)
		}
		end := at + 400
		if end > len(authSource) {
			end = len(authSource)
		}
		if !strings.Contains(authSource[at:end], "localeHeaders()") {
			t.Fatalf("%s must send localeHeaders()", endpoint)
		}
	}
}

func TestWidgetPaletteContract(t *testing.T) {
	if models.DefaultWidgetColor != "#F9CA02" {
		t.Fatalf("models.DefaultWidgetColor = %q, want #F9CA02", models.DefaultWidgetColor)
	}
	root := repositoryRoot(t)

	themeSource := string(readRepoFile(t, root, "widget/src/theme.ts"))
	if !strings.Contains(themeSource, "export const ACCENT = '#F9CA02'") {
		t.Fatal("widget/src/theme.ts must export ACCENT = '#F9CA02'")
	}
	if !strings.Contains(themeSource, "export const DEFAULT_ACCENT = ACCENT") {
		t.Fatal("widget/src/theme.ts must export DEFAULT_ACCENT = ACCENT")
	}

	settingsSource := string(readRepoFile(t, root, "frontend-nextjs/src/views/AgentSettings.tsx"))
	settingsColor := regexp.MustCompile(`(?m)^const DEFAULT_WIDGET_COLOR\s*=\s*['"](#[0-9a-fA-F]{6})['"]`).FindStringSubmatch(settingsSource)
	if settingsColor == nil {
		t.Fatal("AgentSettings.tsx must declare DEFAULT_WIDGET_COLOR")
	}
	if !strings.EqualFold(settingsColor[1], "#F9CA02") {
		t.Fatalf("AgentSettings.tsx DEFAULT_WIDGET_COLOR = %q, want #F9CA02", settingsColor[1])
	}

	themeBytes := readRepoFile(t, root, "widget/src/theme.ts")
	copyBytes := readRepoFile(t, root, "frontend-nextjs/src/design/widgetTheme.ts")
	if bytes.Equal(copyBytes, themeBytes) {
		t.Fatal("frontend-nextjs/src/design/widgetTheme.ts must carry a GENERATED header before the mirror")
	}
	if !bytes.HasSuffix(copyBytes, themeBytes) {
		t.Fatal("frontend-nextjs/src/design/widgetTheme.ts must end with the exact bytes of widget/src/theme.ts")
	}
	header := copyBytes[:len(copyBytes)-len(themeBytes)]
	if !bytes.Contains(header, []byte("GENERATED FILE")) {
		t.Fatal("frontend-nextjs/src/design/widgetTheme.ts header must mark the file GENERATED")
	}

	widgetSource := string(readRepoFile(t, root, "widget/src/BasjooWidget.tsx"))
	colorLiteral := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|hsla?\([^)]*\)`)
	numericRGB := regexp.MustCompile(`rgba?\(\s*\d`)
	for number, line := range strings.Split(widgetSource, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if loc := colorLiteral.FindString(line); loc != "" {
			t.Fatalf("BasjooWidget.tsx:%d contains colour literal %q: %s", number+1, loc, trimmed)
		}
		if numericRGB.MatchString(line) {
			t.Fatalf("BasjooWidget.tsx:%d contains numeric rgb/rgba literal: %s", number+1, trimmed)
		}
		for _, token := range widgetCodeTokens(line) {
			switch token {
			case "transparent", "inherit", "currentColor", "none":
				continue
			case "white", "black", "red", "blue", "green", "gray", "grey", "silver",
				"yellow", "orange", "purple", "pink", "brown", "navy", "teal",
				"maroon", "olive", "lime", "aqua", "fuchsia":
				t.Fatalf("BasjooWidget.tsx:%d contains named CSS colour %q: %s", number+1, token, trimmed)
			}
		}
	}
}

func widgetCodeTokens(line string) []string {
	tokens := make([]string, 0)
	start := -1
	flush := func(end int) {
		if start >= 0 {
			tokens = append(tokens, line[start:end])
			start = -1
		}
	}
	for i, r := range line {
		isToken := r == '_' || r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r)
		if isToken {
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(line))
	return tokens
}

func TestDockerComposeSlimContract(t *testing.T) {
	root := repositoryRoot(t)
	raw := string(readRepoFile(t, root, "docker-compose.yml"))

	var compose struct {
		Name     string `yaml:"name"`
		Services map[string]struct {
			Profiles []string `yaml:"profiles"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal([]byte(raw), &compose); err != nil {
		t.Fatalf("unmarshal docker-compose.yml: %v", err)
	}
	if compose.Name != "basjoo" {
		t.Fatalf("compose name = %q, want basjoo", compose.Name)
	}

	requiredServices := []string{
		"basjoo", "qdrant", "browser", "local-embed", "basjoo-dev", "frontend-dev",
		"allowed-host", "blocked-host", "allowed-host-prod", "blocked-host-prod",
	}
	for _, name := range requiredServices {
		if _, ok := compose.Services[name]; !ok {
			t.Errorf("compose services missing required %q", name)
		}
	}
	for _, name := range []string{"redis", "nginx", "frontend-prod", "backend-prod", "scrapling-service"} {
		if _, ok := compose.Services[name]; ok {
			t.Errorf("compose services still contains retired %q", name)
		}
	}

	if !hasProfile(compose.Services["basjoo"].Profiles, "prod") {
		t.Error("basjoo service must include profile prod")
	}
	for _, name := range []string{"qdrant", "browser", "local-embed", "allowed-host-prod", "blocked-host-prod"} {
		svc, ok := compose.Services[name]
		if !ok {
			continue
		}
		if hasProfile(svc.Profiles, "prod") {
			t.Errorf("%s service must not include profile prod", name)
		}
	}

	if _, ok := compose.Volumes["backend-data"]; !ok {
		t.Error("compose volumes missing backend-data")
	}
	if _, ok := compose.Volumes["redis-data"]; ok {
		t.Error("compose volumes still contains retired redis-data")
	}

	for _, needle := range []string{
		"PUBLIC_HTTPS_PORT", "SMTP_HOST", "LOGIN_RATE_LIMIT_MAX_ATTEMPTS",
		"LOCAL_EMBEDDING_BASE_URL", "LOG_LEVEL",
	} {
		if !strings.Contains(raw, needle) {
			t.Errorf("docker-compose.yml missing %q", needle)
		}
	}
}

func hasProfile(profiles []string, want string) bool {
	for _, profile := range profiles {
		if profile == want {
			return true
		}
	}
	return false
}

func TestStaticSDKPresenceContract(t *testing.T) {
	for _, name := range []string{"sdk.js", "basjoo-logo.png", "widget-demo.html"} {
		data, contentType, err := web.ReadStaticAsset(name, "")
		if err != nil {
			t.Fatalf("ReadStaticAsset(%q): %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("ReadStaticAsset(%q) returned empty bytes", name)
		}
		if strings.TrimSpace(contentType) == "" {
			t.Fatalf("ReadStaticAsset(%q) returned empty content type", name)
		}
	}
}
