package i18n

import (
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestNormalizeLocale(t *testing.T) {
	cases := map[string]string{
		"en":      "en-US",
		"en-us":   "en-US",
		"en_US":   "en-US",
		"zh":      "zh",
		"zh_CN":   "zh-CN",
		"zh-hans": "zh-CN",
		"zh-sg":   "zh-CN",
		"zh-hant": "zh-Hant",
		"zh-tw":   "zh-TW",
		"zh-hk":   "zh-HK",
		"zh-mo":   "zh-HK",
		"fr":      "fr-FR",
		"ja":      "ja-JP",
		"de":      "de-DE",
		"es":      "es-ES",
		"pt-br":   "pt-BR",
		"":        "",
		"   ":     "",
	}
	for input, want := range cases {
		if got := NormalizeLocale(input); got != want {
			t.Errorf("NormalizeLocale(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestParseAcceptLanguage(t *testing.T) {
	header := "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7,fr;q=0.5"
	got := ParseAcceptLanguage(header)
	want := []string{"zh-CN", "zh", "en-US", "fr-FR"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseAcceptLanguage = %#v, want %#v", got, want)
	}
	if got := ParseAcceptLanguage("*;q=0.5, en-GB;q=0.9, zh-TW;q=0.9"); !reflect.DeepEqual(got, []string{"en-GB", "zh-TW"}) {
		t.Fatalf("ordering/dedupe = %#v", got)
	}
}

func TestLocaleFromRequest(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/v1/agent?locale=zh-CN", nil)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if got := LocaleFromRequest(req); got != "zh-CN" {
		t.Fatalf("query locale did not win: %q", got)
	}
	req2 := httptest.NewRequest("GET", "/api/v1/agent", nil)
	req2.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if got := LocaleFromRequest(req2); got != "en-US" {
		t.Fatalf("Accept-Language = %q", got)
	}
	req3 := httptest.NewRequest("GET", "/api/v1/agent", nil)
	if got := LocaleFromRequest(req3); got != DefaultLocale {
		t.Fatalf("default = %q", got)
	}
}

func TestTranslations(t *testing.T) {
	if got := T("Invalid credentials", "zh-CN"); got != "认证失败，请检查邮箱和密码" {
		t.Fatalf("zh = %q", got)
	}
	if got := T("Invalid credentials", "en-US"); got != "Invalid credentials" {
		t.Fatalf("en = %q", got)
	}
	if got := T("Unknown message key", "zh-CN"); got != "Unknown message key" {
		t.Fatalf("missing key = %q", got)
	}
	if len(zhCN) != 29 {
		t.Fatalf("catalog size: zh=%d", len(zhCN))
	}
	if got := T("Password too short", "zh-CN"); got != "密码长度至少为8个字符" {
		t.Fatalf("zh password = %q", got)
	}
	if got := T("Password too short", "en-US"); got != "Password too short" {
		t.Fatalf("en password = %q", got)
	}
}

func TestDocumentProcessingErrors(t *testing.T) {
	if got := GetDocumentProcessingErrorMessageID(""); got != DocumentProcessingFailedMessage {
		t.Fatalf("empty = %q", got)
	}
	if got := GetDocumentProcessingErrorMessageID("INVALID_TEXT_EMPTY: no readable text content"); got != DocumentTextEmptyMessage {
		t.Fatalf("empty text = %q", got)
	}
	if got := GetDocumentProcessingErrorMessageID("UnicodeDecodeError: invalid dimension"); got != DocumentTextUnreadableMessage {
		t.Fatalf("encoding = %q", got)
	}
	if got := GetDocumentProcessingErrorMessageID("INVALID_TEXT_BINARY: file appears binary or unreadable text"); got != DocumentTypeInvalidMessage {
		t.Fatalf("binary = %q", got)
	}
	if got := GetDocumentProcessingErrorMessageID("BadZipFile: File is not a zip file"); got != DocumentTypeInvalidMessage {
		t.Fatalf("invalid doc = %q", got)
	}
	if got := GetDocumentProcessingErrorMessageID("something totally unexpected"); got != DocumentProcessingFailedMessage {
		t.Fatalf("unknown = %q", got)
	}
	if got := LocalizeDocumentProcessingError("INVALID_TEXT_EMPTY: no readable text content", "zh-CN"); got != "未找到可读取的文本内容。请上传包含可读文本的文档。" {
		t.Fatalf("zh localized = %q", got)
	}
	if got := LocalizeDocumentProcessingError("INVALID_TEXT_EMPTY: no readable text content", "en-US"); got != DocumentTextEmptyMessage {
		t.Fatalf("en localized = %q", got)
	}
}
