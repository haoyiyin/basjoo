package models

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestConstants(t *testing.T) {
	if DefaultWidgetColor != "#F9CA02" {
		t.Fatalf("DefaultWidgetColor = %q", DefaultWidgetColor)
	}
	if MaxMessageLength != 1000 || AttachmentMaxFiles != 5 || AttachmentMaxFileBytes != 5*1024*1024 {
		t.Fatal("message/attachment caps wrong")
	}
	if MaxAttachmentPromptChars != 10000 || LeadNameMaxLength != 100 || LeadMessageMaxLength != 2000 {
		t.Fatal("prompt/lead caps wrong")
	}
	if MacroNameMaxLength != 200 || MacroBodyMaxLength != 2500 {
		t.Fatal("macro caps wrong")
	}
	if DefaultBodySizeLimit != 10*1024*1024 || MaxFileSize != 20*1024*1024 || FileUploadBodyLimit != 105*1024*1024 {
		t.Fatal("body size caps wrong")
	}
	if !AllowedExtensions["pdf"] || AllowedExtensions["png"] {
		t.Fatal("AllowedExtensions wrong")
	}
	if ExtToMime["docx"] == "" || ExtToMime["xlsx"] == "" {
		t.Fatal("ExtToMime missing")
	}
	if !ValidAdminRoles["super_admin"] || !ValidAdminRoles["admin"] || !ValidAdminRoles["support"] {
		t.Fatal("ValidAdminRoles wrong")
	}
	if len(EmbeddingProviders) != 4 || len(ProviderTypes) < 13 {
		t.Fatalf("provider lists: %v %v", EmbeddingProviders, ProviderTypes)
	}
}

func TestNormalizeURLAndHashes(t *testing.T) {
	if got := NormalizeURL("  HTTPS://WWW.Example.com/Path/ "); got != "https://example.com/path" {
		t.Fatalf("NormalizeURL = %q", got)
	}
	if got := NormalizeURL("http://www.example.com"); got != "http://example.com" {
		t.Fatalf("NormalizeURL = %q", got)
	}
	if got := NormalisePageText("  hello\t\n world  "); got != "hello world" {
		t.Fatalf("NormalisePageText = %q", got)
	}
	if got := NormalisePageText("a\u00a0b"); got != "a b" {
		t.Fatalf("unicode whitespace = %q", got)
	}
	if got := ComputeContentHash("hello"); got != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("ComputeContentHash = %q", got)
	}
	if ComputeItemHash("a  b") != ComputeItemHash("a b") {
		t.Fatal("item hash should normalise whitespace")
	}
}

func TestPlausibleEmail(t *testing.T) {
	valid := []string{"a@b.co", "first.last+tag@sub.example.com", "x@y.io"}
	for _, value := range valid {
		if !IsPlausibleEmail(value) {
			t.Errorf("expected valid: %q", value)
		}
	}
	invalid := []string{"", "no-at", "@b.co", "a@", "a@@b.co", "a@b", "a@b.c", "a@b.123", "a b@c.co", ".a@b.co", "a..b@c.co", "a@b..co"}
	for _, value := range invalid {
		if IsPlausibleEmail(value) {
			t.Errorf("expected invalid: %q", value)
		}
	}
}

func TestNormalizeWidgetOrigin(t *testing.T) {
	got, err := NormalizeWidgetOrigin("HTTPS://Example.COM:8443/path")
	if err != nil || got != "https://example.com:8443" {
		t.Fatalf("origin = %q, %v", got, err)
	}
	for _, bad := range []string{"", "ftp://example.com", "https://user:pass@example.com", "example.com"} {
		if _, err := NormalizeWidgetOrigin(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestAgentNameWidthAndValidation(t *testing.T) {
	if w := AgentNameDisplayWidth("abc"); w != 3 {
		t.Fatalf("ascii width = %d", w)
	}
	if w := AgentNameDisplayWidth("中文"); w != 4 {
		t.Fatalf("chinese width = %d", w)
	}
	if w := AgentNameDisplayWidth("Ａ"); w != 2 {
		t.Fatalf("fullwidth width = %d", w)
	}
	if got, err := ValidateAgentName("  助手  "); err != nil || got != "助手" {
		t.Fatalf("valid name: %q %v", got, err)
	}
	if _, err := ValidateAgentName("   "); err == nil {
		t.Fatal("blank name accepted")
	}
	if _, err := ValidateAgentName(strings.Repeat("a", 13)); err == nil {
		t.Fatal("over-width ascii accepted")
	}
	if _, err := ValidateAgentName(strings.Repeat("中", 7)); err == nil {
		t.Fatal("over-width chinese accepted")
	}
	if _, err := ValidateAgentName(strings.Repeat("中", 6)); err != nil {
		t.Fatalf("6 chinese should pass: %v", err)
	}
}

func TestFlexTimeFormatsAndJSON(t *testing.T) {
	cases := []string{
		"2024-01-02 03:04:05.123456+00:00",
		"2024-01-02 03:04:05.123456-07:00",
		"2024-01-02 03:04:05.123456",
		"2024-01-02 03:04:05",
		"2024-01-02T03:04:05Z",
		"2024-01-02T03:04:05.123456789Z",
	}
	for _, raw := range cases {
		var ft FlexTime
		if err := ft.Scan(raw); err != nil {
			t.Errorf("Scan(%q): %v", raw, err)
			continue
		}
		if ft.IsZero() {
			t.Errorf("Scan(%q) produced zero time", raw)
		}
	}
	var ft FlexTime
	if err := ft.Scan("2024-01-02 03:04:05.123456+00:00"); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(ft)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(encoded), `"2024-01-02T03:04:05.123456`) {
		t.Fatalf("JSON = %s", encoded)
	}
	var decoded FlexTime
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.Equal(ft.Time) {
		t.Fatalf("roundtrip: %v != %v", decoded.Time, ft.Time)
	}
	var null NullFlexTime
	if data, _ := json.Marshal(null); string(data) != "null" {
		t.Fatalf("null NullFlexTime = %s", data)
	}
	if err := null.Scan(nil); err != nil || null.Valid {
		t.Fatalf("scan nil: %v %v", err, null.Valid)
	}
	if err := null.Scan("2024-01-02 03:04:05"); err != nil || !null.Valid {
		t.Fatalf("scan valid: %v %v", err, null.Valid)
	}
	if val, err := null.Value(); err != nil || val.(time.Time).Year() != 2024 {
		t.Fatal("Value wrong")
	}
}

func TestSchemaJSONShapes(t *testing.T) {
	// Response defaults must serialise [] not null.
	raw, err := json.Marshal(ChatResponse{Reply: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if _, ok := obj["sources"].([]any); !ok {
		t.Fatalf("sources = %#v", obj["sources"])
	}
	if obj["mode"] != "ai" {
		t.Fatalf("mode = %#v", obj["mode"])
	}
	if obj["session_id"] != nil || obj["usage"] != nil {
		t.Fatalf("nulls not present: %v", obj)
	}

	raw, _ = json.Marshal(LeadListResponse{})
	_ = json.Unmarshal(raw, &obj)
	if _, ok := obj["items"].([]any); !ok {
		t.Fatalf("lead items = %#v", obj["items"])
	}

	raw, _ = json.Marshal(AgentConfig{Name: "x"})
	_ = json.Unmarshal(raw, &obj)
	for _, field := range []string{"allowed_widget_origins", "excluded_paths", "starters", "widget_cards"} {
		if _, ok := obj[field].([]any); !ok {
			t.Fatalf("%s = %#v", field, obj[field])
		}
	}

	// Exact snake_case tags for a representative payload.
	raw, _ = json.Marshal(ChatAttachmentPayload{ID: "a", Filename: "f"})
	_ = json.Unmarshal(raw, &obj)
	for _, field := range []string{"id", "session_id", "message_id", "kind", "filename", "mime", "size_bytes", "status", "created_at"} {
		if _, ok := obj[field]; !ok {
			t.Errorf("missing field %q in %v", field, obj)
		}
	}
	if _, exists := obj["text_content"]; exists {
		t.Error("ChatAttachmentPayload must not expose text_content")
	}
}

func TestSanitiseUploadFilename(t *testing.T) {
	if got := SanitiseUploadFilename("../../secret.txt"); got != "secret.txt" {
		t.Fatalf("path traversal = %q", got)
	}
	if got := SanitiseUploadFilename("CON.txt"); got != "_CON.txt" {
		t.Fatalf("device name = %q", got)
	}
	if got := SanitiseUploadFilename("  "); got != "" {
		t.Fatalf("blank = %q", got)
	}
	long := strings.Repeat("a", 300) + ".pdf"
	if got := SanitiseUploadFilename(long); len([]rune(got)) > MaxUploadFilenameLength || !strings.HasSuffix(got, ".pdf") {
		t.Fatalf("long filename = %d chars", len([]rune(got)))
	}
}
