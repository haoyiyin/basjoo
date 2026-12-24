package chat

import (
	"math"
	"strings"
	"unicode"

	"github.com/haoyiyin/basjoo/internal/models"
)

// Answer-quality constants.
const (
	UnansweredMinQuestionChars = 15
	LowConfidenceThreshold     = 0.5

	DefaultRestrictedReply  = models.DefaultRestrictedReply
	DefaultEmptyAnswerReply = models.DefaultEmptyAnswerReply
	DefaultRateLimitReply   = models.DefaultRateLimitReply
)

var BuiltinFallbackReplies = []string{
	DefaultRestrictedReply,
	DefaultEmptyAnswerReply,
	DefaultRateLimitReply,
}

// NormalizeText trims, collapses every whitespace run to one space, and lowercases.
func NormalizeText(text string) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(text))
	inSpace := false
	started := false
	for _, r := range text {
		if unicode.IsSpace(r) {
			if started {
				inSpace = true
			}
			continue
		}
		if inSpace {
			b.WriteByte(' ')
			inSpace = false
		}
		b.WriteRune(r)
		started = true
	}
	return strings.ToLower(b.String())
}

// NonWhitespaceLength counts Unicode runes that are not whitespace.
func NonWhitespaceLength(text string) int {
	count := 0
	for _, r := range text {
		if !unicode.IsSpace(r) {
			count++
		}
	}
	return count
}

// IsRealQuestion requires at least 15 non-whitespace runes.
func IsRealQuestion(text string) bool {
	return NonWhitespaceLength(text) >= UnansweredMinQuestionChars
}

// ComputeConfidence returns the best retrieval signal clamped to 0..1. QA wins
// over KB outright. Non-finite scores are ignored; nil means no signal.
func ComputeConfidence(kbScores, qaScores []float64) *float64 {
	best := func(scores []float64) (float64, bool) {
		found := false
		bestValue := 0.0
		for _, score := range scores {
			if math.IsNaN(score) || math.IsInf(score, 0) {
				continue
			}
			if !found || score > bestValue {
				bestValue = score
				found = true
			}
		}
		return bestValue, found
	}
	if value, ok := best(qaScores); ok {
		clamped := math.Max(0.0, math.Min(1.0, value))
		return &clamped
	}
	if value, ok := best(kbScores); ok {
		clamped := math.Max(0.0, math.Min(1.0, value))
		return &clamped
	}
	return nil
}

// LooksLikeFallback reports whether the answer is a fallback sentence.
func LooksLikeFallback(answer string, restrictedReply *string) bool {
	normalized := NormalizeText(answer)
	if normalized == "" {
		return true
	}
	for _, candidate := range BuiltinFallbackReplies {
		if NormalizeText(candidate) == normalized {
			return true
		}
	}
	if restrictedReply != nil && *restrictedReply != "" {
		if NormalizeText(*restrictedReply) == normalized {
			return true
		}
	}
	return false
}
