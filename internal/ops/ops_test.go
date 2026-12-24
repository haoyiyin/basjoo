package ops

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/models"
)

func openOpsDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.CreateSchema(context.Background(), database); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO workspaces (id, name, owner_email) VALUES (1, 'W', 'w@example.com')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO agents (id, workspace_id, name) VALUES ('agt_test', 1, 'Test')`); err != nil {
		t.Fatal(err)
	}
	return database
}

func strPtr(v string) *string { return &v }

func TestLeadsAndTranscriptClaim(t *testing.T) {
	database := openOpsDB(t)
	ctx := context.Background()
	if _, err := database.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status) VALUES ('s1','agt_test','pub1','active')`); err != nil {
		t.Fatal(err)
	}
	agent := &models.Agent{ID: "agt_test", WorkspaceID: 1}
	session := &models.ChatSession{ID: "s1", AgentID: "agt_test", SessionID: "pub1", Status: "active"}
	lead, created, err := UpsertLead(ctx, database, UpsertLeadInput{
		Agent: agent, Session: session, SessionID: "pub1",
		Name: "Dana", Email: "dana@example.com", Message: "hi", Source: "prechat",
	})
	if err != nil || !created || lead.ID == "" || lead.Source != "prechat" {
		t.Fatalf("create lead = %+v created=%v err=%v", lead, created, err)
	}
	var contactEmail, contactName string
	if err := database.QueryRow(`SELECT contact_email, contact_name FROM chat_sessions WHERE id='s1'`).Scan(&contactEmail, &contactName); err != nil {
		t.Fatal(err)
	}
	if contactEmail != "dana@example.com" || contactName != "Dana" {
		t.Fatalf("mirror email=%q name=%q", contactEmail, contactName)
	}
	lead2, created2, err := UpsertLead(ctx, database, UpsertLeadInput{
		Agent: agent, Session: session, SessionID: "pub1",
		Email: "new@example.com", Message: "callback", Source: "offline-form",
	})
	if err != nil || created2 || lead2.ID != lead.ID || lead2.Name == nil || *lead2.Name != "Dana" {
		t.Fatalf("update lead = %+v created=%v err=%v", lead2, created2, err)
	}
	if lead2.Source != "offline-form" || lead2.Email == nil || *lead2.Email != "new@example.com" {
		t.Fatalf("updated fields = %+v", lead2)
	}
	contacted, err := SetLeadContacted(ctx, database, lead.ID, true)
	if err != nil || !contacted.Contacted || !contacted.ContactedAt.Valid {
		t.Fatalf("contacted = %+v err=%v", contacted, err)
	}
	cleared, err := SetLeadContacted(ctx, database, lead.ID, false)
	if err != nil || cleared.Contacted || cleared.ContactedAt.Valid {
		t.Fatalf("cleared = %+v err=%v", cleared, err)
	}
	if NormalizeLeadSource("bogus") != SourceOfflineForm || NormalizeLeadSource(" trigger ") != SourceTrigger {
		t.Fatal("lead source normalize")
	}

	claimed, sentAt, err := TouchTranscriptSent(ctx, database, "s1")
	if err != nil || !claimed || sentAt == nil {
		t.Fatalf("claim = %v %v %v", claimed, sentAt, err)
	}
	claimed2, sentAt2, err := TouchTranscriptSent(ctx, database, "s1")
	if err != nil || claimed2 || sentAt2 == nil || !sentAt2.Equal(*sentAt) {
		t.Fatalf("second claim = %v %v %v", claimed2, sentAt2, err)
	}
	if err := ReleaseTranscriptClaim(ctx, database, "s1"); err != nil {
		t.Fatal(err)
	}
	claimed3, _, err := TouchTranscriptSent(ctx, database, "s1")
	if err != nil || !claimed3 {
		t.Fatalf("reclaim = %v %v", claimed3, err)
	}
}

func TestTranscriptRenderAndSend(t *testing.T) {
	// No title, no messages.
	body := RenderTranscript("", "sess_x", nil, nil, "")
	if !strings.Contains(body, "Basjoo — conversation transcript") || !strings.Contains(body, "(no messages)") {
		t.Fatalf("empty body = %q", body)
	}
	created := time.Date(2024, 3, 4, 12, 0, 0, 0, time.UTC)
	human := "human"
	messages := []models.ChatMessage{
		{Role: "user", Content: "What is the price?", CreatedAt: models.FlexTime{Time: created}},
		{Role: "assistant", Content: "It is $10.", SenderType: strPtr("agent"), CreatedAt: models.FlexTime{Time: created}},
		{Role: "user", Content: "Can a human confirm?", CreatedAt: models.FlexTime{Time: created}},
		{Role: "assistant", Content: "Yes.", SenderType: &human, CreatedAt: models.FlexTime{Time: created}},
	}
	body = RenderTranscript("Acme Bot", "sess_acme_1", messages, &created, "Dana")
	for _, want := range []string{
		"Acme Bot — conversation transcript",
		"Session: sess_acme_1",
		"Started: 2024-03-04T12:00:00+00:00",
		"Visitor: Dana",
		"Dana: What is the price?",
		"Acme Bot: It is $10.",
		"Operator: Yes.",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q in:\n%s", want, body)
		}
	}

	cfg := &config.Config{SMTPHost: "smtp.example.com", SMTPUser: "u@x.com", SMTPUseTLS: true}
	smtpCfg := SMTPConfigFromConfig(cfg)
	if !smtpCfg.Configured() || smtpCfg.Port != 587 || smtpCfg.Sender != "u@x.com" || !smtpCfg.UseTLS {
		t.Fatalf("smtp config = %+v", smtpCfg)
	}
	if SMTPConfigFromConfig(&config.Config{}).Configured() {
		t.Fatal("empty smtp configured")
	}
	if err := SendTranscriptEmail(context.Background(), &config.Config{}, "a@b.com", "s", "b"); err != ErrSMTPNotConfigured {
		t.Fatalf("unconfigured err = %v", err)
	}
	if err := SendTranscriptEmail(context.Background(), cfg, "  ", "s", "b"); err == nil || !strings.Contains(err.Error(), "No recipient") {
		t.Fatalf("blank recipient err = %v", err)
	}

	// Minimal fake SMTP server for a real (non-TLS) send.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan string, 1)
	var once sync.Once
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		writer := bufio.NewWriter(conn)
		write := func(line string) {
			_, _ = writer.WriteString(line + "\r\n")
			_ = writer.Flush()
		}
		write("220 localhost ESMTP")
		inData := false
		var data strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if inData {
				if line == "." {
					inData = false
					write("250 OK")
					once.Do(func() { received <- data.String() })
					continue
				}
				data.WriteString(line + "\n")
				continue
			}
			upper := strings.ToUpper(line)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				write("250 localhost")
			case strings.HasPrefix(upper, "MAIL FROM"):
				write("250 OK")
			case strings.HasPrefix(upper, "RCPT TO"):
				write("250 OK")
			case upper == "DATA":
				write("354 End data with <CR><LF>.<CR><LF>")
				inData = true
			case upper == "QUIT":
				write("221 Bye")
				return
			default:
				write("250 OK")
			}
		}
	}()
	host, portString, _ := net.SplitHostPort(listener.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portString, "%d", &port)
	sendCfg := &config.Config{SMTPHost: host, SMTPPort: port, SMTPFrom: "no-reply@example.com", SMTPUseTLS: false}
	if err := SendTranscriptEmail(context.Background(), sendCfg, "visitor@example.com", "Hi", "line one\nline two\n"); err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case msg := <-received:
		if !strings.Contains(msg, "Subject: Hi") || !strings.Contains(msg, "line one") || !strings.Contains(msg, "line two") {
			t.Fatalf("received = %q", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no mail received")
	}
}

func TestWebhooksEnqueueSignAndDrain(t *testing.T) {
	if len(WebhookEvents) != 7 {
		t.Fatalf("events = %d", len(WebhookEvents))
	}
	body, err := BuildPayload("lead.created", "agent-x", map[string]any{"lead_id": "l1"})
	if err != nil || !strings.Contains(body, `"event":"lead.created"`) {
		t.Fatalf("payload = %q err=%v", body, err)
	}
	if _, err := BuildPayload("session.exploded", "a", map[string]any{}); err == nil {
		t.Fatal("unknown event accepted")
	}
	expected := "sha256=" + hex.EncodeToString(hmac.New(sha256.New, []byte("k")).Sum(nil))
	_ = expected
	mac := hmac.New(sha256.New, []byte("k"))
	mac.Write([]byte(body))
	if SignPayload("k", []byte(body)) != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("signature mismatch")
	}

	database := openOpsDB(t)
	ctx := context.Background()
	agent := &models.Agent{ID: "agt_test", WebhookURL: strPtr("http://example.invalid")}
	if err := EnqueueWebhook(ctx, database, agent, "session.created", map[string]any{"session_id": "s1"}); err != nil {
		t.Fatal(err)
	}
	var status, payload string
	var attempts int
	if err := database.QueryRow(`SELECT status, payload, attempts FROM webhook_deliveries`).Scan(&status, &payload, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || attempts != 0 || !strings.Contains(payload, `"session_id":"s1"`) {
		t.Fatalf("row status=%s attempts=%d payload=%s", status, attempts, payload)
	}
	if err := EnqueueWebhook(ctx, database, &models.Agent{ID: "agt_test"}, "session.created", nil); err != nil {
		t.Fatal(err)
	}
	var count int
	_ = database.QueryRow(`SELECT COUNT(*) FROM webhook_deliveries`).Scan(&count)
	if count != 1 {
		t.Fatalf("empty endpoint should write no row: count=%d", count)
	}

	// Deliver with httptest and verify signature over exact bytes.
	var gotSig, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get(SignatureHeader)
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.WriteHeader(200)
	}))
	defer server.Close()
	secret := "whsec_test"
	enc, err := cryptoNewEncryptorForTest()
	if err != nil {
		t.Fatal(err)
	}
	encrypted := enc.Encrypt(secret)
	if _, err := database.Exec(`UPDATE agents SET webhook_url = ?, webhook_secret = ? WHERE id='agt_test'`, server.URL, encrypted); err != nil {
		t.Fatal(err)
	}
	stats, err := DrainPendingWebhooks(ctx, database, enc, server.Client(), 50, time.Now().UTC())
	if err != nil || stats.Delivered != 1 || stats.Retrying != 0 || stats.Failed != 0 {
		t.Fatalf("drain stats = %+v err=%v", stats, err)
	}
	mac = hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(gotBody))
	if gotSig != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("delivered sig = %q body=%q", gotSig, gotBody)
	}
	if err := database.QueryRow(`SELECT status FROM webhook_deliveries`).Scan(&status); err != nil || status != "delivered" {
		t.Fatalf("status=%s err=%v", status, err)
	}

	// Failing endpoint: 3 attempts with growing backoff.
	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer failServer.Close()
	if _, err := database.Exec(`UPDATE agents SET webhook_url = ? WHERE id='agt_test'`, failServer.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`DELETE FROM webhook_deliveries`); err != nil {
		t.Fatal(err)
	}
	if err := EnqueueWebhook(ctx, database, agent, "message.created", map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE agents SET webhook_url = ? WHERE id='agt_test'`, failServer.URL); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	var waits []time.Duration
	for attempt := 1; attempt <= WebhookMaxAttempts; attempt++ {
		stats, err := DrainPendingWebhooks(ctx, database, enc, failServer.Client(), 50, base)
		if err != nil {
			t.Fatal(err)
		}
		var rowStatus string
		var rowAttempts int
		var next models.NullFlexTime
		var lastError sql.NullString
		if err := database.QueryRow(`SELECT status, attempts, next_attempt_at, last_error FROM webhook_deliveries`).Scan(&rowStatus, &rowAttempts, &next, &lastError); err != nil {
			t.Fatal(err)
		}
		if rowAttempts != attempt {
			t.Fatalf("attempt %d got %d", attempt, rowAttempts)
		}
		if attempt < WebhookMaxAttempts {
			if rowStatus != "pending" || !next.Valid || stats.Retrying != 1 {
				t.Fatalf("retry row status=%s next=%v stats=%+v", rowStatus, next, stats)
			}
			waits = append(waits, next.Time.Sub(base))
			base = next.Time.Add(time.Second)
		} else if rowStatus != "failed" || stats.Failed != 1 || !strings.Contains(lastError.String, "500") {
			t.Fatalf("final row status=%s err=%q stats=%+v", rowStatus, lastError.String, stats)
		}
	}
	if len(waits) != 2 || waits[1] <= waits[0] {
		t.Fatalf("backoff waits = %v", waits)
	}
	if err := EnqueueLeadCreated(ctx, database, agent, &models.Lead{ID: "l1", Source: "offline-form"}); err != nil {
		// agent model's webhook URL is still example.invalid, but enqueue is local only.
		t.Fatal(err)
	}
}

func cryptoNewEncryptorForTest() (*crypto.Encryptor, error) {
	return crypto.NewEncryptor("test-encryption-key")
}

func TestOutcomeClassifier(t *testing.T) {
	question := "退款窗口是多长时间？"
	now := time.Now().UTC()
	if got := ClassifySnapshot(SessionSnapshot{
		SessionDBID: "s", AgentID: "a", Status: "closed", Mode: "human", HumanRepliedAt: &now,
		Messages: []SnapshotMessage{{Role: "user", Content: question}},
	}); got == nil || got.Outcome != "escalated" || got.Topic == nil || *got.Topic != question {
		t.Fatalf("escalated = %+v", got)
	}
	if got := ClassifySnapshot(SessionSnapshot{
		SessionDBID: "s", AgentID: "a", Status: "closed", Mode: "ai", ClosedBy: "visitor",
		Messages: []SnapshotMessage{{Role: "user", Content: "还在吗？"}},
	}); got.Outcome != "resolved" {
		t.Fatalf("visitor close = %+v", got)
	}
	if got := ClassifySnapshot(SessionSnapshot{
		SessionDBID: "s", AgentID: "a", Status: "closed", Mode: "ai",
		Messages: []SnapshotMessage{
			{Role: "user", Content: question},
			{Role: "assistant", Content: "抱歉我无法回答", IsUnanswered: true},
		},
	}); got.Outcome != "no-answer" {
		t.Fatalf("no answer = %+v", got)
	}
	if got := ClassifySnapshot(SessionSnapshot{
		SessionDBID: "s", AgentID: "a", Status: "closed", Mode: "ai",
		Messages: []SnapshotMessage{{Role: "user", Content: "在吗"}},
	}); got.Outcome != "abandoned" {
		t.Fatalf("abandoned = %+v", got)
	}
	if got := ClassifySnapshot(SessionSnapshot{
		SessionDBID: "s", AgentID: "a", Status: "resolved", Mode: "ai",
		Messages: []SnapshotMessage{
			{Role: "user", Content: "问题"},
			{Role: "assistant", Content: "回答"},
		},
	}); got.Outcome != "resolved" {
		t.Fatalf("resolved = %+v", got)
	}
	long := strings.Repeat("你", 130)
	topic := DeriveTopic(SessionSnapshot{Messages: []SnapshotMessage{{Role: "user", Content: "  " + long + "\n"}}})
	if topic == nil || len([]rune(*topic)) != 100 {
		t.Fatalf("topic truncate = %v", topic)
	}

	database := openOpsDB(t)
	ctx := context.Background()
	if _, err := database.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status, mode, updated_at, created_at) VALUES ('quiet','agt_test','pub1','closed','ai','2024-01-01 00:00:00','2024-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status, mode, updated_at, created_at) VALUES ('fresh','agt_test','pub2','closed','ai','2024-01-01 00:55:00','2024-01-01 00:55:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status, mode, updated_at, created_at) VALUES ('active','agt_test','pub3','active','ai','2024-01-01 00:00:00','2024-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO chat_messages (session_id, role, content) VALUES ('quiet','user','退款窗口是多长时间？')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO chat_messages (session_id, role, content) VALUES ('quiet','assistant','30 天')`); err != nil {
		t.Fatal(err)
	}
	count, err := ClassifyQuietSessionsBatch(ctx, database, 30, 50, time.Date(2024, 1, 1, 1, 0, 0, 0, time.UTC))
	if err != nil || count != 1 {
		t.Fatalf("classified = %d err=%v", count, err)
	}
	var outcome, topicValue sql.NullString
	if err := database.QueryRow(`SELECT outcome, topic FROM chat_sessions WHERE id='quiet'`).Scan(&outcome, &topicValue); err != nil {
		t.Fatal(err)
	}
	if outcome.String != "resolved" || topicValue.String != "退款窗口是多长时间？" {
		t.Fatalf("row outcome=%q topic=%q", outcome.String, topicValue.String)
	}
	var freshOutcome sql.NullString
	_ = database.QueryRow(`SELECT outcome FROM chat_sessions WHERE id='fresh'`).Scan(&freshOutcome)
	if freshOutcome.Valid {
		t.Fatal("fresh session classified")
	}
}

func TestAnalytics(t *testing.T) {
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	window, err := ResolveWindow("7d", now)
	if err != nil {
		t.Fatal(err)
	}
	if window.End.Sub(window.Start) != 7*24*time.Hour || window.PreviousEnd != window.Start || window.Days != 7 {
		t.Fatalf("window = %+v", window)
	}
	if _, err := ResolveWindow("forever", now); err == nil {
		t.Fatal("unknown range accepted")
	}
	if WindowLabel(7, "zh-CN") != "vs 前 7 天" || WindowLabel(1, "en-US") != "vs previous 1 day" || WindowLabel(7, "") != "vs previous 7 days" {
		t.Fatal("window labels")
	}
	if _, err := WindowFromBounds(window.Start, window.Start); err == nil {
		t.Fatal("zero bounds accepted")
	}
	tile := BuildTile(0, 0, false, "vs previous 7 days")
	if tile.DeltaKind != "none" || tile.DeltaPct != nil {
		t.Fatalf("zero tile = %+v", tile)
	}
	tile = BuildTile(5, 0, false, "label")
	if tile.DeltaKind != "new" || tile.DeltaPct != nil || tile.Delta != 5 {
		t.Fatalf("new tile = %+v", tile)
	}
	tile = BuildTile(150, 100, false, "label")
	if tile.DeltaKind != "pct" || tile.DeltaPct == nil || *tile.DeltaPct != 50 || tile.Delta != 50 {
		t.Fatalf("pct tile = %+v", tile)
	}
	if len(FrozenMetric(tile)) != 4 {
		t.Fatal("frozen keys")
	}
	if CSVCell("=SUM(A1)") != "'=SUM(A1)" || CSVCell("'=x") != "'=x" || CSVCell("plain") != "plain" {
		t.Fatal("csv cell")
	}

	database := openOpsDB(t)
	ctx := context.Background()
	seed := []string{
		`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status, mode, created_at) VALUES ('s1','agt_test','pub1','v1','closed','ai','2024-01-01 10:00:00')`,
		`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status, mode, created_at) VALUES ('s2','agt_test','pub2','v2','resolved','ai','2024-01-02 10:00:00')`,
		`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status, mode, created_at) VALUES ('s0','agt_test','pub0','v0','closed','ai','2023-12-25 10:00:00')`,
		`INSERT INTO chat_messages (session_id, role, content, created_at, rating) VALUES ('s1','user','你们的退款窗口是多长时间？','2024-01-01 10:00:00',1)`,
		`INSERT INTO chat_messages (session_id, role, content, created_at, confidence, is_unanswered) VALUES ('s1','assistant','30天','2024-01-01 10:01:00',0.8,0)`,
		`INSERT INTO chat_messages (session_id, role, content, created_at, rating) VALUES ('s2','user','  你们的退款窗口是多长时间？ ','2024-01-02 10:00:00',-1)`,
		`INSERT INTO chat_messages (session_id, role, content, created_at, is_unanswered) VALUES ('s2','assistant','抱歉','2024-01-02 10:01:00',1)`,
		`INSERT INTO leads (id, agent_id, created_at, source) VALUES ('l1','agt_test','2024-01-01 12:00:00','offline-form')`,
		`INSERT INTO chat_sessions (id, agent_id, session_id, status, outcome, created_at) VALUES ('s3','agt_test','pub3','closed','resolved','2024-01-02 12:00:00')`,
	}
	for _, stmt := range seed {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	metrics, err := CollectMetrics(ctx, database, []string{"agt_test"}, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if metrics.Sessions != 3 || metrics.Visitors != 2 || metrics.Conversations != 2 || metrics.Messages != 4 ||
		metrics.AIReplies != 2 || metrics.Answered != 1 || metrics.Unanswered != 1 || metrics.Leads != 1 ||
		metrics.NegativeFeedback != 1 || metrics.PositiveFeedbackRate != 0.5 || metrics.AvgConfidence == nil || *metrics.AvgConfidence != 0.8 {
		t.Fatalf("metrics = %+v", metrics)
	}
	funnel := FunnelSummary(metrics)
	if funnel.Opens != 3 || funnel.Conversations != 2 || funnel.Leads != 1 || funnel.ConversationRate != 0.6667 || funnel.LeadRate != 0.5 {
		t.Fatalf("funnel = %+v", funnel)
	}
	rows, err := DailySeries(ctx, database, []string{"agt_test"}, start, end)
	if err != nil || len(rows) != 2 {
		t.Fatalf("daily rows=%v err=%v", rows, err)
	}
	if rows[0].Sessions != 1 || rows[0].Messages != 2 || rows[0].Leads != 1 || rows[0].AvgConfidence == nil || *rows[0].AvgConfidence != 0.8 {
		t.Fatalf("row0 = %+v", rows[0])
	}
	if rows[1].Unanswered != 1 || rows[1].NegativeFeedback != 1 {
		t.Fatalf("row1 = %+v", rows[1])
	}
	csv := BuildCSV(rows)
	if !strings.HasPrefix(csv, "\xef\xbb\xbfdate,sessions,messages,answered,unanswered,leads,negative_feedback,avg_confidence\r\n") ||
		!strings.Contains(csv, "2024-01-01,1,2,1,0,1,0,0.8\r\n") || !strings.HasSuffix(csv, "\r\n") {
		t.Fatalf("csv = %q", csv)
	}
	split, err := OutcomeSplit(ctx, database, []string{"agt_test"}, start, end)
	if err != nil || split.Total != 3 || split.Classified != 1 || split.Unclassified != 2 || split.Resolved != 1 {
		t.Fatalf("split = %+v err=%v", split, err)
	}
	top, err := TopUnanswered(ctx, database, []string{"agt_test"}, start, end, 5)
	if err != nil || len(top) != 1 || top[0].Occurrences != 1 || top[0].MessageID == nil || top[0].Question != "你们的退款窗口是多长时间？" {
		t.Fatalf("top = %+v err=%v", top, err)
	}
	// Second identical normalised question should group with the first.
	if _, err := database.Exec(`INSERT INTO chat_messages (session_id, role, content, created_at, is_unanswered) VALUES ('s1','user','你们的发票是怎么开的？可以开专票吗？','2024-01-01 11:00:00',0)`); err != nil {
		t.Fatal(err)
	}
}
