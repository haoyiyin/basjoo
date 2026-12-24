// Package i18n embeds the backend translation catalogs and locale negotiation.
package i18n

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const (
	DefaultLocale = "zh-CN"
)

// SupportedLocales mirrors SUPPORTED_LOCALES in backend/i18n/core.py.
var SupportedLocales = []string{"zh-CN", "en-US"}

// RuntimeFallbackLocales mirrors RUNTIME_FALLBACK_LOCALES.
var RuntimeFallbackLocales = []string{"en-US", "zh-CN"}

var localeAliasMap = map[string]string{
	"en":      "en-US",
	"fr":      "fr-FR",
	"ja":      "ja-JP",
	"de":      "de-DE",
	"es":      "es-ES",
	"zh-hans": "zh-CN",
	"zh-cn":   "zh-CN",
	"zh-sg":   "zh-CN",
	"zh-hant": "zh-Hant",
	"zh-tw":   "zh-TW",
	"zh-hk":   "zh-HK",
	"zh-mo":   "zh-HK",
}

var zhCN = map[string]string{
	"Invalid credentials":                              "认证失败，请检查邮箱和密码",
	"Not logged in":                                    "未登录，请先登录",
	"Session expired, please log in again":             "登录已过期，请重新登录",
	"User not found":                                   "用户不存在",
	"Account has been deactivated":                     "账户已被禁用",
	"Invalid email or password":                        "邮箱或密码不正确",
	"Email already registered":                         "邮箱已被注册",
	"Current password is incorrect":                    "当前密码不正确",
	"Password too short":                               "密码长度至少为8个字符",
	"System already has an administrator":              "系统已有管理员，请联系现有管理员进行账户管理",
	"Agent not found":                                  "未找到指定的 Agent",
	"URL fetching failed":                              "URL 抓取失败",
	"Index rebuild failed":                             "索引重建失败",
	"Operation successful":                             "操作成功",
	"URL added successfully":                           "URL 添加成功",
	"QA item imported successfully":                    "Q&A 条目导入成功",
	"Q&A item updated successfully":                    "Q&A 条目更新成功",
	"Q&A item deleted successfully":                    "Q&A 条目删除成功",
	"Too many login attempts. Please try again later.": "登录尝试次数过多，请稍后再试",
	"Request body too large":                           "请求体过大",
	"Document processing failed. Please upload a valid, readable document and try again.":               "文档处理失败。请上传有效且可读取的文档后重试。",
	"File content could not be read. Please upload a valid text document encoded as UTF-8.":             "无法读取文件内容。请上传使用 UTF-8 编码的有效文本文件。",
	"No readable text could be found. Please upload a document that contains readable text.":            "未找到可读取的文本内容。请上传包含可读文本的文档。",
	"File content does not match the selected document type. Please upload a valid, readable document.": "文件内容与所选文档类型不匹配。请上传有效且可读取的文档。",
	"SMTP is not configured":              "SMTP 未配置",
	"Could not send the transcript email": "无法发送对话记录邮件",
	"Transcript sent":                     "对话记录已发送",
	"Transcript was already sent":         "对话记录已发送过",
	"This session has no contact email":   "该会话没有联系邮箱",
}

// NormalizeLocale canonicalises a locale tag (case, underscore and aliases),
// returning "" when the input has no usable locale component.
func NormalizeLocale(locale string) string {
	if strings.TrimSpace(locale) == "" {
		return ""
	}
	cleaned := strings.ReplaceAll(strings.TrimSpace(locale), "_", "-")
	if cleaned == "" {
		return ""
	}
	rawParts := strings.Split(cleaned, "-")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	normalizedParts := []string{strings.ToLower(parts[0])}
	for _, part := range parts[1:] {
		if len(part) == 4 && isAlpha(part) {
			normalizedParts = append(normalizedParts, titleCase(part))
		} else if (len(part) == 2 || len(part) == 3) && isAlpha(part) {
			normalizedParts = append(normalizedParts, strings.ToUpper(part))
		} else {
			normalizedParts = append(normalizedParts, part)
		}
	}
	joined := strings.Join(normalizedParts, "-")
	if alias, ok := localeAliasMap[strings.ToLower(joined)]; ok {
		return alias
	}
	return joined
}

func isAlpha(s string) bool {
	for _, r := range s {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return s != ""
}

func titleCase(s string) string {
	r := []rune(strings.ToLower(s))
	if len(r) == 0 {
		return s
	}
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

func dedupePreserveOrder(locales []string) []string {
	seen := make(map[string]bool, len(locales))
	ordered := make([]string, 0, len(locales))
	for _, locale := range locales {
		normalized := NormalizeLocale(locale)
		if normalized == "" || seen[normalized] {
			continue
		}
		seen[normalized] = true
		ordered = append(ordered, normalized)
	}
	return ordered
}

// BuildLocaleFallbacks mirrors build_locale_fallbacks in the Python backend.
func BuildLocaleFallbacks(locale string) []string {
	normalized := NormalizeLocale(locale)
	if normalized == "" {
		return append([]string(nil), RuntimeFallbackLocales...)
	}
	fallbacks := []string{normalized}
	language := normalized
	if idx := strings.IndexByte(normalized, '-'); idx >= 0 {
		language = normalized[:idx]
	}
	lowerNormalized := strings.ToLower(normalized)
	if language == "zh" {
		if strings.Contains(normalized, "Hant") || lowerNormalized == "zh-tw" || lowerNormalized == "zh-hk" || lowerNormalized == "zh-mo" {
			fallbacks = append(fallbacks, "zh-Hant", "zh-TW", "zh-HK", "zh-CN", "zh")
		} else {
			fallbacks = append(fallbacks, "zh-Hans", "zh-CN", "zh")
		}
	} else {
		if preferred, ok := localeAliasMap[language]; ok {
			fallbacks = append(fallbacks, preferred)
		}
		fallbacks = append(fallbacks, language)
	}
	fallbacks = append(fallbacks, RuntimeFallbackLocales...)
	return dedupePreserveOrder(fallbacks)
}

type acceptCandidate struct {
	quality float64
	index   int
	locale  string
}

// ParseAcceptLanguage parses an Accept-Language header in descending quality
// order, preserving the original order for equal qualities.
func ParseAcceptLanguage(headerValue string) []string {
	candidates := make([]acceptCandidate, 0)
	for index, rawPart := range strings.Split(headerValue, ",") {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			continue
		}
		segments := strings.Split(part, ";")
		localePart := strings.TrimSpace(segments[0])
		if localePart == "*" {
			continue
		}
		quality := 1.0
		for _, param := range segments[1:] {
			param = strings.TrimSpace(param)
			if !strings.HasPrefix(param, "q=") {
				continue
			}
			if value, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil && !math.IsNaN(value) {
				quality = value
			} else {
				quality = 0.0
			}
			break
		}
		normalized := NormalizeLocale(localePart)
		if normalized != "" {
			candidates = append(candidates, acceptCandidate{quality: quality, index: index, locale: normalized})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].quality == candidates[j].quality {
			return candidates[i].index < candidates[j].index
		}
		return candidates[i].quality > candidates[j].quality
	})
	ordered := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		ordered = append(ordered, candidate.locale)
	}
	return dedupePreserveOrder(ordered)
}

// LocaleFromRequest resolves the request locale: ?locale=, then the first
// supported Accept-Language candidate, then the default.
func LocaleFromRequest(r *http.Request) string {
	if r == nil {
		return DefaultLocale
	}
	if locale := NormalizeLocale(r.URL.Query().Get("locale")); locale != "" {
		return locale
	}
	for _, candidate := range ParseAcceptLanguage(r.Header.Get("Accept-Language")) {
		if candidate != "" {
			return candidate
		}
	}
	return DefaultLocale
}

// T translates msgID for locale, falling back to the msgID itself when absent.
func T(msgID, locale string) string {
	normalized := NormalizeLocale(locale)
	if normalized == "" {
		normalized = DefaultLocale
	}
	switch normalized {
	case "en-US":
		// English msgids are the source strings, so en-US is the identity map.
		return msgID
	case "zh-CN":
		if translated, ok := zhCN[msgID]; ok {
			return translated
		}
		return msgID
	default:
		// Unsupported locales use the default catalog, as in Python.
		if translated, ok := zhCN[msgID]; ok {
			return translated
		}
		return msgID
	}
}

const (
	DocumentProcessingFailedMessage = "Document processing failed. Please upload a valid, readable document and try again."
	DocumentTextUnreadableMessage   = "File content could not be read. Please upload a valid text document encoded as UTF-8."
	DocumentTextEmptyMessage        = "No readable text could be found. Please upload a document that contains readable text."
	DocumentTypeInvalidMessage      = "File content does not match the selected document type. Please upload a valid, readable document."
)

var (
	documentTextBinarySignatures = []string{
		"invalid_text_binary",
		"binary or unreadable text",
	}
	documentTextEncodingSignatures = []string{
		"invalid_text_encoding",
		"not valid utf-8",
		"utf-8 codec can't decode",
		"unicodedecodeerror",
	}
	documentTextEmptySignatures = []string{
		"invalid_text_empty",
		"no readable text content",
		"no chunks generated",
	}
	documentInvalidDocumentSignatures = []string{
		"badzipfile",
		"file is not a zip file",
		"package not found",
		"packagenotfounderror",
		"office open xml",
		"no /root object",
		"pdfsyntaxerror",
		"invalid pdf",
		"end-of-file marker",
		"excel file format cannot be determined",
		"not a valid .docx",
	}
)

func matchesAnySignature(message string, signatures []string) bool {
	for _, signature := range signatures {
		if strings.Contains(message, signature) {
			return true
		}
	}
	return false
}

// GetDocumentProcessingErrorMessageID maps a raw stored processing error to a
// client-safe message id (or the generic failure message id).
func GetDocumentProcessingErrorMessageID(rawError string) string {
	normalizedError := strings.Join(strings.Fields(strings.ToLower(rawError)), " ")
	if normalizedError == "" {
		return DocumentProcessingFailedMessage
	}
	if matchesAnySignature(normalizedError, documentTextEmptySignatures) {
		return DocumentTextEmptyMessage
	}
	if matchesAnySignature(normalizedError, documentTextEncodingSignatures) {
		return DocumentTextUnreadableMessage
	}
	if matchesAnySignature(normalizedError, documentTextBinarySignatures) {
		return DocumentTypeInvalidMessage
	}
	if matchesAnySignature(normalizedError, documentInvalidDocumentSignatures) {
		return DocumentTypeInvalidMessage
	}
	return DocumentProcessingFailedMessage
}

// LocalizeDocumentProcessingError returns the localized, sanitized failure text.
func LocalizeDocumentProcessingError(rawError, locale string) string {
	return T(GetDocumentProcessingErrorMessageID(rawError), locale)
}
