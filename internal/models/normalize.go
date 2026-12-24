package models

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"unicode"
)

// NormalizeURL normalises a URL for deduplication, matching backend/models.py.
func NormalizeURL(raw string) string {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasSuffix(normalized, "/") {
		normalized = normalized[:len(normalized)-1]
	}
	if strings.HasPrefix(normalized, "https://www.") {
		normalized = "https://" + strings.TrimPrefix(normalized, "https://www.")
	} else if strings.HasPrefix(normalized, "http://www.") {
		normalized = "http://" + strings.TrimPrefix(normalized, "http://www.")
	}
	return normalized
}

// NormalisePageText collapses every whitespace run to one space and trims,
// matching backend/models.py:normalise_page_text.
func NormalisePageText(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	inSpace := false
	for _, r := range trimmed {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

// ComputeContentHash returns the lowercase SHA-256 hex digest of content.
func ComputeContentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// ComputeItemHash returns the SHA-256 hex digest of the normalised page text.
func ComputeItemHash(content string) string {
	return ComputeContentHash(NormalisePageText(content))
}

// IsPlausibleEmail performs the same structural check as backend/api/v1/schemas.py.
func IsPlausibleEmail(value string) bool {
	if value == "" || len([]rune(value)) > 255 {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) {
			return false
		}
	}
	at := strings.IndexByte(value, '@')
	if at < 0 {
		return false
	}
	local := value[:at]
	domain := value[at+1:]
	if local == "" || strings.Contains(domain, "@") {
		return false
	}
	if strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") || strings.Contains(local, "..") {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" {
			return false
		}
	}
	tld := []rune(labels[len(labels)-1])
	if len(tld) < 2 {
		return false
	}
	allDigits := true
	for _, r := range tld {
		if !unicode.IsDigit(r) {
			allDigits = false
			break
		}
	}
	return !allDigits
}

// NormalizeWidgetOrigin validates and canonicalises a widget origin.
func NormalizeWidgetOrigin(origin string) (string, error) {
	raw := strings.TrimSpace(origin)
	if raw == "" {
		return "", errors.New("Widget origin cannot be empty")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return "", errors.New("Widget origins must start with http:// or https://")
	}
	if parsed.User != nil {
		return "", errors.New("Widget origins cannot include credentials")
	}
	return scheme + "://" + strings.ToLower(parsed.Host), nil
}

var wideCodePointRanges = [][2]rune{
	{0x1100, 0x115f},
	{0x231a, 0x231b},
	{0x2329, 0x232a},
	{0x23e9, 0x23ec},
	{0x23f0, 0x23f0},
	{0x23f3, 0x23f3},
	{0x25fd, 0x25fe},
	{0x2614, 0x2615},
	{0x2648, 0x2653},
	{0x267f, 0x267f},
	{0x2693, 0x2693},
	{0x26a1, 0x26a1},
	{0x26aa, 0x26ab},
	{0x26bd, 0x26be},
	{0x26c4, 0x26c5},
	{0x26ce, 0x26ce},
	{0x26d4, 0x26d4},
	{0x26ea, 0x26ea},
	{0x26f2, 0x26f3},
	{0x26f5, 0x26f5},
	{0x26fa, 0x26fa},
	{0x26fd, 0x26fd},
	{0x2705, 0x2705},
	{0x270a, 0x270b},
	{0x2728, 0x2728},
	{0x274c, 0x274c},
	{0x274e, 0x274e},
	{0x2753, 0x2755},
	{0x2757, 0x2757},
	{0x2795, 0x2797},
	{0x27b0, 0x27b0},
	{0x27bf, 0x27bf},
	{0x2b1b, 0x2b1c},
	{0x2b50, 0x2b50},
	{0x2b55, 0x2b55},
	{0x2e80, 0xa4cf},
	{0xac00, 0xd7a3},
	{0xf900, 0xfaff},
	{0xfe10, 0xfe19},
	{0xfe30, 0xfe6f},
	{0xff00, 0xff60},
	{0xffe0, 0xffe6},
	{0x1f004, 0x1f004},
	{0x1f0cf, 0x1f0cf},
	{0x1f18e, 0x1f18e},
	{0x1f191, 0x1f19a},
	{0x1f200, 0x1f202},
	{0x1f210, 0x1f23b},
	{0x1f240, 0x1f248},
	{0x1f250, 0x1f251},
	{0x1f300, 0x1f64f},
	{0x1f680, 0x1f6ff},
	{0x1f900, 0x1f9ff},
	{0x1fa70, 0x1faff},
	{0x20000, 0x3fffd},
}

func isWideRune(r rune) bool {
	for _, rng := range wideCodePointRanges {
		if r >= rng[0] && r <= rng[1] {
			return true
		}
	}
	return false
}

// AgentNameDisplayWidth counts display units (wide/full-width = 2, others = 1).
func AgentNameDisplayWidth(value string) int {
	width := 0
	for _, r := range value {
		if isWideRune(r) {
			width += 2
		} else {
			width++
		}
	}
	return width
}

// ValidateAgentName trims and validates an agent name against the display-width
// cap, returning the stripped value.
func ValidateAgentName(value string) (string, error) {
	stripped := strings.TrimSpace(value)
	if stripped == "" {
		return "", errors.New("Agent name cannot be empty")
	}
	if AgentNameDisplayWidth(stripped) > AgentNameMaxDisplayWidth {
		return "", errors.New("Agent name must be at most 12 display units (12 ASCII characters or 6 Chinese characters)")
	}
	return stripped, nil
}

// SanitiseUploadFilename mirrors the key rules from kb_document_processor.py.
func SanitiseUploadFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	// basename: both separators
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if r == '/' || r == '\\' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.Join(strings.Fields(b.String()), " ")
	if cleaned == "" {
		return ""
	}
	upper := strings.ToUpper(cleaned)
	base := upper
	if idx := strings.IndexByte(base, '.'); idx >= 0 {
		base = base[:idx]
	}
	deviceNames := map[string]bool{
		"CON": true, "PRN": true, "AUX": true, "NUL": true,
		"COM1": true, "COM2": true, "COM3": true, "COM4": true,
		"COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
		"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true,
		"LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	}
	if deviceNames[base] {
		cleaned = "_" + cleaned
	}
	if len([]rune(cleaned)) > MaxUploadFilenameLength {
		ext := ""
		if idx := strings.LastIndexByte(cleaned, '.'); idx >= 0 {
			ext = cleaned[idx:]
		}
		limit := MaxUploadFilenameLength - len([]rune(ext))
		runes := []rune(cleaned)
		if limit < 0 {
			limit = 0
		}
		cleaned = string(runes[:limit]) + ext
		if len([]rune(cleaned)) > MaxUploadFilenameLength {
			cleaned = string([]rune(cleaned)[:MaxUploadFilenameLength])
		}
	}
	return cleaned
}
