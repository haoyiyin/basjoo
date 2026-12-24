package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/haoyiyin/basjoo/internal/models"
)

// Keyword matching constants.
const (
	MinKeywordLength = 2
	MaxKeywords      = 20
	MaxKeywordLength = 40
)

var nonWordPattern = regexp.MustCompile(`[^\p{L}\p{N}_]+`)

// KeywordHit is one served Q&A pair.
type KeywordHit struct {
	QaID     string   `json:"qa_id"`
	Question string   `json:"question"`
	Answer   string   `json:"answer"`
	Score    float64  `json:"score"`
	Matched  []string `json:"matched"`
}

// NormalizeKeywordText folds NFKC, lowercases, turns non-word runs into a
// single space, and trims.
func NormalizeKeywordText(text string) string {
	if text == "" {
		return ""
	}
	folded := strings.ToLower(norm.NFKC.String(text))
	spaced := nonWordPattern.ReplaceAllString(folded, " ")
	return strings.TrimSpace(spaced)
}

// NormalizeKeywordList validates, normalizes and deduplicates keywords,
// preserving order.
func NormalizeKeywordList(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	normalised := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, input := range raw {
		keyword := NormalizeKeywordText(input)
		if utf8.RuneCountInString(keyword) < MinKeywordLength {
			return nil, errors.New("keyword_too_short: " + strings.TrimSpace(input))
		}
		if utf8.RuneCountInString(keyword) > MaxKeywordLength {
			return nil, errors.New("keyword_too_long: " + keyword)
		}
		if seen[keyword] {
			continue
		}
		seen[keyword] = true
		normalised = append(normalised, keyword)
		if len(normalised) > MaxKeywords {
			return nil, fmt.Errorf("too_many_keywords: %d > %d", len(normalised), MaxKeywords)
		}
	}
	return normalised, nil
}

func itemKeywords(item models.QaItem) []string {
	if item.Keywords == nil {
		return nil
	}
	raw := strings.TrimSpace(*item.Keywords)
	if raw == "" || raw == "null" {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		// Defensive fallback: a plain comma-separated string.
		parsed = raw
	}
	var rawKeywords []string
	switch value := parsed.(type) {
	case []any:
		for _, entry := range value {
			if text, ok := entry.(string); ok {
				rawKeywords = append(rawKeywords, text)
			}
		}
	case []string:
		rawKeywords = value
	case string:
		rawKeywords = strings.Split(value, ",")
	default:
		return nil
	}
	keywords := make([]string, 0, len(rawKeywords))
	for _, keyword := range rawKeywords {
		normalised := NormalizeKeywordText(keyword)
		if utf8.RuneCountInString(normalised) < MinKeywordLength {
			continue
		}
		keywords = append(keywords, normalised)
	}
	return keywords
}

// MatchKeywords returns the best deterministic match for message, or nil.
func MatchKeywords(items []models.QaItem, message string) *KeywordHit {
	normalisedMessage := NormalizeKeywordText(message)
	if normalisedMessage == "" {
		return nil
	}
	paddedMessage := " " + normalisedMessage + " "

	var best *KeywordHit
	bestHits := 0
	bestScore := 0.0
	bestID := ""
	for _, item := range items {
		if !item.Enabled {
			continue
		}
		keywords := itemKeywords(item)
		if len(keywords) == 0 {
			continue
		}
		matched := make([]string, 0)
		for _, keyword := range keywords {
			if strings.Contains(paddedMessage, " "+keyword+" ") || strings.Contains(normalisedMessage, keyword) {
				matched = append(matched, keyword)
			}
		}
		if len(matched) == 0 {
			continue
		}
		score := float64(len(matched))
		hits := item.Hits
		better := best == nil ||
			score > bestScore ||
			(score == bestScore && hits > bestHits) ||
			(score == bestScore && hits == bestHits && item.ID < bestID)
		if better {
			best = &KeywordHit{
				QaID:     item.ID,
				Question: item.Question,
				Answer:   item.Answer,
				Score:    score,
				Matched:  matched,
			}
			bestScore = score
			bestHits = hits
			bestID = item.ID
		}
	}
	return best
}

// MatchForKB runs one SELECT over one KB's enabled pairs and then matches.
func MatchForKB(ctx context.Context, sqlDB *sql.DB, kbID, message string) (*KeywordHit, error) {
	if kbID == "" || sqlDB == nil {
		return nil, nil
	}
	rows, err := sqlDB.QueryContext(ctx, `
		SELECT id, kb_id, question, answer, enabled, hits, keywords, source
		FROM qa_items
		WHERE kb_id = ? AND enabled = 1`, kbID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]models.QaItem, 0)
	for rows.Next() {
		var item models.QaItem
		var keywords sql.NullString
		var source sql.NullString
		if err := rows.Scan(&item.ID, &item.KBID, &item.Question, &item.Answer, &item.Enabled, &item.Hits, &keywords, &source); err != nil {
			return nil, err
		}
		if keywords.Valid {
			value := keywords.String
			item.Keywords = &value
		}
		if source.Valid {
			item.Source = source.String
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	return MatchKeywords(items, message), nil
}

// KeywordModeEnabled reports whether the agent opts into the keyword path.
func KeywordModeEnabled(agent *models.Agent) bool {
	if agent == nil {
		return false
	}
	return strings.ToLower(strings.TrimSpace(agent.FallbackMode)) == "keyword"
}
