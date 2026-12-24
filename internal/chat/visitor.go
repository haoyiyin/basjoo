package chat

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/models"
)

// Visitor identity constants.
const (
	IdentityMismatch   = "identity_mismatch"
	DigestHexLength    = 64
	Separator          = ":"
	MaxEmailLength     = 254
	MaxVisitorIDLength = MaxEmailLength + 1 + DigestHexLength
)

var identityEmailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// NormalizeEmail is the canonical form the HMAC is computed over.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// ComputeIdentityDigest returns HMAC-SHA256(secret, normalized email) as lowercase hex.
func ComputeIdentityDigest(secret, email string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(NormalizeEmail(email)))
	return hex.EncodeToString(mac.Sum(nil))
}

// BuildVisitorIdentity returns the signed visitor id for this email.
func BuildVisitorIdentity(secret, email string) string {
	normalized := NormalizeEmail(email)
	return normalized + Separator + ComputeIdentityDigest(secret, normalized)
}

// SplitVisitorIdentity returns (email, digest, ok) for a shaped identity.
func SplitVisitorIdentity(visitorID string) (string, string, bool) {
	value := strings.TrimSpace(visitorID)
	if utf8.RuneCountInString(value) > MaxVisitorIDLength {
		return "", "", false
	}
	idx := strings.LastIndex(value, Separator)
	if idx <= 0 || idx == len(value)-1 {
		return "", "", false
	}
	email := value[:idx]
	digest := value[idx+1:]
	if email == "" || digest == "" {
		return "", "", false
	}
	if !identityEmailPattern.MatchString(email) {
		return "", "", false
	}
	if utf8.RuneCountInString(digest) != DigestHexLength {
		return "", "", false
	}
	lowerDigest := strings.ToLower(digest)
	for _, ch := range lowerDigest {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return "", "", false
		}
	}
	return email, lowerDigest, true
}

func constantTimeEqualDigest(presented, expected string) bool {
	presentedHash := sha256.Sum256([]byte(presented))
	expectedHash := sha256.Sum256([]byte(expected))
	return hmac.Equal(presentedHash[:], expectedHash[:])
}

func agentIdentitySecret(agent *models.Agent, enc *crypto.Encryptor) *string {
	if agent == nil || agent.IdentitySecret == nil {
		return nil
	}
	stored := *agent.IdentitySecret
	if stored == "" {
		return nil
	}
	if enc == nil && crypto.IsEncrypted(stored) {
		return nil
	}
	decrypted, err := enc.Decrypt(stored)
	if err != nil || decrypted == "" {
		return nil
	}
	return &decrypted
}

// IdentityRequired reports whether this agent accepts only signed identities.
func IdentityRequired(agent *models.Agent, enc *crypto.Encryptor) bool {
	return agentIdentitySecret(agent, enc) != nil
}

// VerifyVisitorIdentity reports whether visitorID is correctly signed for this agent.
func VerifyVisitorIdentity(agent *models.Agent, enc *crypto.Encryptor, visitorID string) bool {
	secret := agentIdentitySecret(agent, enc)
	if secret == nil {
		return true
	}
	email, presented, ok := SplitVisitorIdentity(visitorID)
	if !ok {
		return false
	}
	expected := ComputeIdentityDigest(*secret, email)
	return constantTimeEqualDigest(presented, expected)
}

// VerifiedIdentityEmail returns the email behind a cryptographically verified
// identity, or "" when not verifiable.
func VerifiedIdentityEmail(agent *models.Agent, enc *crypto.Encryptor, visitorID string) string {
	secret := agentIdentitySecret(agent, enc)
	if secret == nil {
		return ""
	}
	if !VerifyVisitorIdentity(agent, enc, visitorID) {
		return ""
	}
	email, _, ok := SplitVisitorIdentity(visitorID)
	if !ok {
		return ""
	}
	return email
}

// IsSignedIdentity is a shape check only.
func IsSignedIdentity(visitorID string) bool {
	_, _, ok := SplitVisitorIdentity(visitorID)
	return ok
}

// VisitorDeletionStats holds row counts and session ids for a visitor deletion.
type VisitorDeletionStats struct {
	Sessions             int      `json:"sessions"`
	Messages             int      `json:"messages"`
	Leads                int      `json:"leads"`
	Feedback             int      `json:"feedback"`
	Attachments          int      `json:"attachments"`
	AttachmentSessionIDs []string `json:"attachment_session_ids"`
}

func scopedAgentIDs(agentIDs []string) []string {
	if len(agentIDs) == 0 {
		return []string{"__no_agent__"}
	}
	return agentIDs
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimRight(strings.Repeat("?,", n), ",")
}

func argsForIDs(ids []string) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

// DeleteVisitorData deletes one visitor's rows inside the caller's transaction.
// It never commits, so the caller controls when the deletion becomes visible.
func DeleteVisitorData(ctx context.Context, tx *sql.Tx, visitorID string, agentIDs []string, verifiedEmail string) (*VisitorDeletionStats, error) {
	scoped := scopedAgentIDs(agentIDs)
	in := placeholders(len(scoped))
	idArgs := argsForIDs(scoped)
	sessionSubquery := fmt.Sprintf(`SELECT id FROM chat_sessions WHERE agent_id IN (%s) AND visitor_id = ?`, in)

	// Thumbs votes live on the visitor's own message rows; count before deleting.
	feedbackQuery := fmt.Sprintf(`SELECT COUNT(*) FROM chat_messages WHERE session_id IN (%s) AND rating IS NOT NULL AND rating != 0`, sessionSubquery)
	feedbackArgs := append(append([]any{}, idArgs...), visitorID)
	var feedback int
	if err := tx.QueryRowContext(ctx, feedbackQuery, feedbackArgs...).Scan(&feedback); err != nil {
		return nil, err
	}

	// Leads first: a lead may point at a session; verified identities also sweep
	// unlinked leads by email on the caller's agents.
	var leadResult sql.Result
	var err error
	if verifiedEmail != "" {
		leadQuery := fmt.Sprintf(`DELETE FROM leads WHERE session_id IN (%s) OR (agent_id IN (%s) AND LOWER(email) = ?)`, sessionSubquery, in)
		args := append(append([]any{}, idArgs...), visitorID)
		args = append(args, idArgs...)
		args = append(args, verifiedEmail)
		leadResult, err = tx.ExecContext(ctx, leadQuery, args...)
	} else {
		leadQuery := fmt.Sprintf(`DELETE FROM leads WHERE session_id IN (%s)`, sessionSubquery)
		leadResult, err = tx.ExecContext(ctx, leadQuery, feedbackArgs...)
	}
	if err != nil {
		return nil, err
	}
	leads, err := leadResult.RowsAffected()
	if err != nil {
		return nil, err
	}

	// Collect session ids before the rows disappear so the caller can sweep files.
	idQuery := fmt.Sprintf(`SELECT id FROM chat_sessions WHERE agent_id IN (%s) AND visitor_id = ?`, in)
	rows, err := tx.QueryContext(ctx, idQuery, feedbackArgs...)
	if err != nil {
		return nil, err
	}
	attachmentSessionIDs := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		attachmentSessionIDs = append(attachmentSessionIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	attachmentQuery := fmt.Sprintf(`DELETE FROM chat_attachments WHERE session_id IN (%s)`, sessionSubquery)
	attachmentResult, err := tx.ExecContext(ctx, attachmentQuery, feedbackArgs...)
	if err != nil {
		return nil, err
	}
	attachments, err := attachmentResult.RowsAffected()
	if err != nil {
		return nil, err
	}

	messageQuery := fmt.Sprintf(`DELETE FROM chat_messages WHERE session_id IN (%s)`, sessionSubquery)
	messageResult, err := tx.ExecContext(ctx, messageQuery, feedbackArgs...)
	if err != nil {
		return nil, err
	}
	messages, err := messageResult.RowsAffected()
	if err != nil {
		return nil, err
	}

	sessionQuery := fmt.Sprintf(`DELETE FROM chat_sessions WHERE agent_id IN (%s) AND visitor_id = ?`, in)
	sessionResult, err := tx.ExecContext(ctx, sessionQuery, feedbackArgs...)
	if err != nil {
		return nil, err
	}
	sessions, err := sessionResult.RowsAffected()
	if err != nil {
		return nil, err
	}

	return &VisitorDeletionStats{
		Sessions:             int(sessions),
		Messages:             int(messages),
		Leads:                int(leads),
		Feedback:             feedback,
		Attachments:          int(attachments),
		AttachmentSessionIDs: attachmentSessionIDs,
	}, nil
}
