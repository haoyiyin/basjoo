package chat

import (
	"context"
	"database/sql"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/haoyiyin/basjoo/internal/models"
)

// Spam screening constants.
const (
	PausedStatus     = "paused"
	SpamCheckBase    = 2
	SpamCheckMaxTurn = 64
	spamMinLength    = 8
)

var spamLadder = []int{2, 4, 8, 16, 32, 64}

var spamURLPattern = regexp.MustCompile(`(?i)https?://`)

var promoTerms = []string{
	"代刷",
	"刷单",
	"兼职日结",
	"博彩",
	"赌场",
	"开户入金",
	"免费领取",
	"点击链接",
	"加微信",
	"加微",
	"联系客服领取",
	"稳赚",
	"内幕消息",
	"加密货币投资",
	"usdt",
	"casino",
	"viagra",
	"cialis",
	"porn",
	"xxx",
	"free money",
	"click here",
	"earn per day",
	"work from home",
}

// SpamCheckIndices returns the answered-turn indices screened up to maxTurn.
func SpamCheckIndices(maxTurn int) []int {
	if maxTurn < SpamCheckBase {
		return []int{}
	}
	upper := maxTurn
	if upper > SpamCheckMaxTurn {
		upper = SpamCheckMaxTurn
	}
	indices := make([]int, 0)
	for turn := SpamCheckBase; turn <= upper; turn *= 2 {
		indices = append(indices, turn)
	}
	return indices
}

// IsSampledTurn reports whether the 1-based answered turn is screened.
func IsSampledTurn(turnNumber int) bool {
	if turnNumber < SpamCheckBase || turnNumber > SpamCheckMaxTurn {
		return false
	}
	for _, turn := range spamLadder {
		if turn == turnNumber {
			return true
		}
	}
	return false
}

// NextAnsweredTurn returns the 1-based index of the turn about to be answered.
func NextAnsweredTurn(s *models.ChatSession) int {
	if s == nil {
		return 1
	}
	return s.AITurnCount + 1
}

func hasRepeatRun(text string, minRun int) bool {
	if minRun <= 0 {
		return false
	}
	runes := []rune(text)
	if len(runes) < minRun {
		return false
	}
	run := 1
	for i := 1; i < len(runes); i++ {
		if runes[i] == runes[i-1] {
			run++
			if run >= minRun {
				return true
			}
		} else {
			run = 1
		}
	}
	return false
}

func removeWhitespace(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hasPhoneRun(text string, minDigits int) bool {
	count := 0
	for _, r := range text {
		if unicode.IsDigit(r) {
			count++
			if count >= minDigits {
				return true
			}
		} else {
			count = 0
		}
	}
	return false
}

// ClassifyMessage returns why text looks like abuse, or "" when it is fine.
func ClassifyMessage(text string) string {
	body := strings.TrimSpace(text)
	if utf8.RuneCountInString(body) < spamMinLength {
		return ""
	}

	if len(spamURLPattern.FindAllStringIndex(body, -1)) >= 4 {
		return "url_flood"
	}

	if hasRepeatRun(body, 12) {
		return "repeated_chars"
	}

	collapsed := removeWhitespace(body)
	if utf8.RuneCountInString(collapsed) >= 40 {
		distinct := map[rune]bool{}
		for _, r := range collapsed {
			distinct[r] = true
		}
		if len(distinct) <= 6 {
			return "low_diversity"
		}
	}

	lowered := strings.ToLower(collapsed)
	hitSet := map[string]bool{}
	for _, term := range promoTerms {
		if strings.Contains(lowered, term) {
			hitSet[term] = true
		}
	}
	if len(hitSet) == 0 {
		return ""
	}
	hits := make([]string, 0, len(hitSet))
	for term := range hitSet {
		hits = append(hits, term)
	}
	sort.Strings(hits)
	if len(hits) >= 2 {
		return "promo"
	}
	if spamURLPattern.MatchString(body) {
		return "promo_link"
	}
	if hasPhoneRun(collapsed, 11) {
		return "promo_contact"
	}
	return ""
}

// IsSpam reports whether text should pause the session.
func IsSpam(text string) bool {
	return ClassifyMessage(text) != ""
}

// ScreenAnsweredTurn screens a sampled turn and pauses the session on a hit.
func ScreenAnsweredTurn(ctx context.Context, sqlDB *sql.DB, s *models.ChatSession, message string) (string, error) {
	if !ShouldAIAnswer(s) {
		return "", nil
	}
	turn := NextAnsweredTurn(s)
	if !IsSampledTurn(turn) {
		return "", nil
	}
	reason := ClassifyMessage(message)
	if reason == "" {
		return "", nil
	}
	s.Status = PausedStatus
	if sqlDB != nil {
		if _, err := sqlDB.ExecContext(ctx, `UPDATE chat_sessions SET status = ? WHERE id = ?`, PausedStatus, s.ID); err != nil {
			return "", err
		}
	}
	return reason, nil
}
