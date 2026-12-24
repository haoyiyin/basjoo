package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/models"
)

func openChatDB(t *testing.T) *sql.DB {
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

func TestBusinessHours(t *testing.T) {
	agent := &models.Agent{}
	if !IsOnline(agent, time.Date(2024, 3, 4, 3, 0, 0, 0, time.UTC)) {
		t.Fatal("no config must be always online")
	}
	if NextTransition(agent, time.Now()) != nil {
		t.Fatal("no config must have no transition")
	}
	raw := `{"timezone":"Asia/Shanghai","schedule":[{"day":0,"start":540,"end":1080}]}`
	agent.BusinessHours = &raw
	mondayNoon := time.Date(2024, 3, 4, 12, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if !IsOnline(agent, mondayNoon) {
		t.Fatal("Monday 12:00 Shanghai should be online")
	}
	tuesdayNoon := mondayNoon.AddDate(0, 0, 1)
	if IsOnline(agent, tuesdayNoon) {
		t.Fatal("Tuesday should be offline")
	}
	beforeClose := time.Date(2024, 3, 4, 17, 59, 0, 0, time.FixedZone("CST", 8*3600))
	tr := NextTransition(agent, beforeClose)
	if tr == nil || tr.Hour() != 18 || tr.Minute() != 0 {
		t.Fatalf("next transition = %v", tr)
	}
	if payload := ConfigPayload(agent); payload["timezone"] != "Asia/Shanghai" {
		t.Fatalf("payload = %v", payload)
	}

	wrap := `{"timezone":"Asia/Shanghai","schedule":[{"day":0,"start":1320,"end":120}]}`
	agent.BusinessHours = &wrap
	if !IsOnline(agent, time.Date(2024, 3, 4, 23, 30, 0, 0, time.FixedZone("CST", 8*3600))) {
		t.Fatal("wrap before midnight")
	}
	if !IsOnline(agent, time.Date(2024, 3, 5, 1, 30, 0, 0, time.FixedZone("CST", 8*3600))) {
		t.Fatal("wrap after midnight")
	}
	if IsOnline(agent, time.Date(2024, 3, 5, 3, 0, 0, 0, time.FixedZone("CST", 8*3600))) {
		t.Fatal("wrap closed after 02:00")
	}
	next := NextTransition(agent, time.Date(2024, 3, 4, 23, 30, 0, 0, time.FixedZone("CST", 8*3600)))
	if next == nil || next.Hour() != 2 || next.Day() != 5 {
		t.Fatalf("wrap transition = %v", next)
	}

	bad := `{"timezone":"Not/AZone","schedule":[{"day":0,"start":0,"end":60}]}`
	agent.BusinessHours = &bad
	if !IsOnline(agent, time.Now()) || NextTransition(agent, time.Now()) != nil {
		t.Fatal("bad config must be always online")
	}

	// DST: Europe/London Saturday/Sunday 09:00-17:00.
	london := `{"timezone":"Europe/London","schedule":[{"day":5,"start":540,"end":1020},{"day":6,"start":540,"end":1020}]}`
	agent.BusinessHours = &london
	sat1600 := time.Date(2024, 3, 30, 16, 0, 0, 0, time.UTC)
	sun1600 := time.Date(2024, 3, 31, 16, 0, 0, 0, time.UTC)
	if !IsOnline(agent, sat1600) || IsOnline(agent, sun1600) {
		t.Fatal("DST local wall-clock check failed")
	}

	msg := "  away now "
	agent.AwayMessage = &msg
	if got := AwayMessage(agent); got == nil || *got != msg {
		t.Fatalf("away = %v", got)
	}
}

func TestSessionStateAndAnswerQuality(t *testing.T) {
	session := &models.ChatSession{Status: "active", Mode: ""}
	if SessionMode(session) != AIMode || !ShouldAIAnswer(session) || NoAnswerReason(session) != "" {
		t.Fatal("active default session should answer")
	}
	if got := AnswerGate(session, &models.Agent{}, time.Now()); got != "" {
		t.Fatalf("gate = %q", got)
	}
	raw := `{"timezone":"Asia/Shanghai","schedule":[{"day":0,"start":0,"end":60}]}`
	closedAgent := &models.Agent{BusinessHours: &raw}
	if got := AnswerGate(session, closedAgent, time.Date(2024, 3, 5, 12, 0, 0, 0, time.UTC)); got != AfterHours {
		t.Fatalf("after hours gate = %q", got)
	}
	session.Status = "taken_over"
	if ShouldAIAnswer(session) || NoAnswerReason(session) != "taken_over" {
		t.Fatal("taken over should not answer")
	}
	session.Status = "active"
	session.Mode = "human"
	if ShouldAIAnswer(session) || NoAnswerReason(session) != "human" {
		t.Fatal("human mode should not answer")
	}
	session.Mode = "ai"
	if NoAnswerReason(nil) != "missing" {
		t.Fatal("nil reason should be missing")
	}
	if !MarkHumanReplied(session, time.Now()) || MarkHumanReplied(session, time.Now()) {
		t.Fatal("mark human replied must be once")
	}

	if NormalizeText("  Hello \t\n WORLD  ") != "hello world" {
		t.Fatal("normalize text")
	}
	if NonWhitespaceLength(" a b ") != 2 || IsRealQuestion(strings.Repeat("a", 14)) || !IsRealQuestion(strings.Repeat("a", 15)) {
		t.Fatal("real question gate")
	}
	if ComputeConfidence(nil, nil) != nil {
		t.Fatal("no scores must be nil")
	}
	if got := ComputeConfidence([]float64{0.9}, []float64{0.8}); got == nil || *got != 0.8 {
		t.Fatalf("qa confidence = %v", got)
	}
	if got := ComputeConfidence([]float64{2.0}, nil); got == nil || *got != 1.0 {
		t.Fatalf("clamped = %v", got)
	}
	restricted := "自定义 兜底"
	if !LooksLikeFallback(" 自定义 兜底 ", &restricted) {
		t.Fatal("restricted reply should look like fallback")
	}
	if !LooksLikeFallback("", nil) || LooksLikeFallback("real answer", &restricted) {
		t.Fatal("fallback detection")
	}
}

func TestSpamScreening(t *testing.T) {
	got := SpamCheckIndices(16)
	want := []int{2, 4, 8, 16}
	if len(got) != len(want) {
		t.Fatalf("indices = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("indices = %v", got)
		}
	}
	if !IsSampledTurn(64) || IsSampledTurn(65) || IsSampledTurn(1) {
		t.Fatal("sampled turns")
	}
	spam := "兼职日结 加微信 稳赚不赔 https://a.example.com https://b.example.com https://c.example.com https://d.example.com"
	if ClassifyMessage(spam) != "url_flood" && ClassifyMessage(spam) != "promo" {
		t.Fatalf("spam class = %q", ClassifyMessage(spam))
	}
	if ClassifyMessage(strings.Repeat("a", 24)) != "repeated_chars" {
		t.Fatal("repeat")
	}
	if ClassifyMessage("请问你们的退款窗口是多长时间呢？") != "" {
		t.Fatal("benign flagged")
	}
	if ClassifyMessage("hi") != "" {
		t.Fatal("short flagged")
	}

	database := openChatDB(t)
	if _, err := database.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status, ai_turn_count) VALUES ('s1', 'agt_test', 'sess_1', 'active', 1)`); err != nil {
		t.Fatal(err)
	}
	session := &models.ChatSession{ID: "s1", AgentID: "agt_test", SessionID: "sess_1", Status: "active", Mode: "ai", AITurnCount: 1}
	reason, err := ScreenAnsweredTurn(context.Background(), database, session, spam)
	if err != nil || reason == "" || session.Status != "paused" {
		t.Fatalf("screen = %q %v %s", reason, err, session.Status)
	}
	var status string
	if err := database.QueryRow(`SELECT status FROM chat_sessions WHERE id='s1'`).Scan(&status); err != nil || status != "paused" {
		t.Fatalf("db status = %q %v", status, err)
	}
}

func TestVisitorIdentityAndDeletion(t *testing.T) {
	secret := "host-secret"
	email := "Ada@Example.com"
	identity := BuildVisitorIdentity(secret, email)
	first, digest, ok := SplitVisitorIdentity(identity)
	if !ok || first != "ada@example.com" || len(digest) != 64 {
		t.Fatalf("split = %q %q %v", first, digest, ok)
	}
	if !IsSignedIdentity(identity) || IsSignedIdentity("not-an-identity") {
		t.Fatal("shape check")
	}
	enc, err := crypto.NewEncryptor("encryption-secret")
	if err != nil {
		t.Fatal(err)
	}
	encrypted := enc.Encrypt(secret)
	agent := &models.Agent{IdentitySecret: &encrypted}
	if !IdentityRequired(agent, enc) {
		t.Fatal("identity should be required")
	}
	if !VerifyVisitorIdentity(agent, enc, identity) {
		t.Fatal("valid identity rejected")
	}
	forged := "ada@example.com:" + strings.Repeat("a", 64)
	if VerifyVisitorIdentity(agent, enc, forged) {
		t.Fatal("forged accepted")
	}
	if VerifiedIdentityEmail(agent, enc, identity) != "ada@example.com" {
		t.Fatal("verified email")
	}
	unsignedAgent := &models.Agent{}
	if !VerifyVisitorIdentity(unsignedAgent, enc, "anonymous") {
		t.Fatal("unsigned agent must accept anonymous")
	}
	if VerifiedIdentityEmail(unsignedAgent, enc, identity) != "" {
		t.Fatal("unsigned agent must not derive email")
	}

	database := openChatDB(t)
	ctx := context.Background()
	visitor := "delete@example.com:aaaa"
	seed := []string{
		`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status) VALUES ('s1','agt_test','pub1','` + visitor + `','closed')`,
		`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status) VALUES ('s2','agt_test','pub2','` + visitor + `','closed')`,
		`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status) VALUES ('s3','agt_test','pub3','keep','closed')`,
		`INSERT INTO chat_messages (session_id, role, content, rating) VALUES ('s1','user','hi',1)`,
		`INSERT INTO chat_messages (session_id, role, content) VALUES ('s1','assistant','hello')`,
		`INSERT INTO chat_messages (session_id, role, content) VALUES ('s2','user','bye')`,
		`INSERT INTO chat_messages (session_id, role, content) VALUES ('s3','user','keep')`,
		`INSERT INTO chat_attachments (id, session_id, kind, filename, size_bytes, status) VALUES ('a1','s1','document','a.txt',1,'parsed')`,
		`INSERT INTO chat_attachments (id, session_id, kind, filename, size_bytes, status) VALUES ('a2','s3','document','b.txt',1,'parsed')`,
		`INSERT INTO leads (id, agent_id, session_id, email, source) VALUES ('l1','agt_test','pub1','delete@example.com','prechat')`,
		`INSERT INTO leads (id, agent_id, session_id, email, source) VALUES ('l2','agt_test',NULL,'delete@example.com','offline-form')`,
		`INSERT INTO leads (id, agent_id, session_id, email, source) VALUES ('l3','agt_test',NULL,'keep@example.com','offline-form')`,
	}
	for _, stmt := range seed {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := DeleteVisitorData(ctx, tx, visitor, []string{"agt_test"}, "delete@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if stats.Sessions != 2 || stats.Messages != 3 || stats.Leads != 2 || stats.Feedback != 1 || stats.Attachments != 1 {
		body, _ := json.Marshal(stats)
		t.Fatalf("stats = %s", body)
	}
	if len(stats.AttachmentSessionIDs) != 2 {
		t.Fatalf("attachment sessions = %v", stats.AttachmentSessionIDs)
	}
	var remainingSessions, remainingLeads int
	_ = database.QueryRow(`SELECT COUNT(*) FROM chat_sessions`).Scan(&remainingSessions)
	_ = database.QueryRow(`SELECT COUNT(*) FROM leads`).Scan(&remainingLeads)
	if remainingSessions != 1 || remainingLeads != 1 {
		t.Fatalf("remaining sessions=%d leads=%d", remainingSessions, remainingLeads)
	}
}

func TestProceduresAndKeywords(t *testing.T) {
	database := openChatDB(t)
	ctx := context.Background()
	steps := `[{"text":"第一步。","requires_action":null},{"text":"第二步。","requires_action":null}]`
	if _, err := database.Exec(`INSERT INTO procedures (id, agent_id, name, steps, enabled, created_at) VALUES ('p1','agt_test','退款流程',?,1,'2024-01-01 00:00:00')`, steps); err != nil {
		t.Fatal(err)
	}
	agent := &models.Agent{ID: "agt_test", PrechatMode: "off"}
	if !AvailableChannelActions(agent)["link"] || AvailableChannelActions(agent)["form"] {
		t.Fatal("channel actions")
	}
	agent.PrechatMode = "optional"
	if !AvailableChannelActions(agent)["form"] {
		t.Fatal("form should be available")
	}
	if _, err := database.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status) VALUES ('s1','agt_test','pub','active')`); err != nil {
		t.Fatal(err)
	}
	session := &models.ChatSession{ID: "s1", AgentID: "agt_test", Status: "active"}
	block, err := ResolveActiveProcedure(ctx, database, session, agent)
	if err != nil || !strings.Contains(block, "本轮只执行第 1 步") || session.ProcedureStep != 1 {
		t.Fatalf("step1 block=%q err=%v step=%d", block, err, session.ProcedureStep)
	}
	block, err = ResolveActiveProcedure(ctx, database, session, agent)
	if err != nil || !strings.Contains(block, "本轮只执行第 2 步") || session.ProcedureStep != 2 {
		t.Fatalf("step2 block=%q err=%v step=%d", block, err, session.ProcedureStep)
	}
	block, err = ResolveActiveProcedure(ctx, database, session, agent)
	if err != nil || block != "" || session.ActiveProcedureID != nil || session.ProcedureStep != 0 {
		t.Fatalf("detach block=%q err=%v", block, err)
	}

	agent.PrechatMode = "off"
	if _, err := database.Exec(`UPDATE procedures SET steps = ? WHERE id='p1'`, `[{"text":"需要电话","requires_action":"phone"}]`); err != nil {
		t.Fatal(err)
	}
	if block, _ := ResolveActiveProcedure(ctx, database, session, agent); block != "" {
		t.Fatalf("unsupported action should skip all: %q", block)
	}

	if NormalizeKeywordText("Ａ，Ｂ？！") != "a b" || NormalizeKeywordText("  Return POLICY ") != "return policy" {
		t.Fatal("keyword normalize")
	}
	list, err := NormalizeKeywordList([]string{"Ｒｅｔｕｒｎ", "return", "退款"})
	if err != nil || len(list) != 2 || list[0] != "return" || list[1] != "退款" {
		t.Fatalf("list = %v %v", list, err)
	}
	if _, err := NormalizeKeywordList([]string{"a"}); err == nil {
		t.Fatal("short keyword accepted")
	}
	items := []models.QaItem{
		{ID: "qa_b", Question: "q", Answer: "a", Enabled: true, Hits: 2, Keywords: strPtr(`["退款"]`)},
		{ID: "qa_a", Question: "q", Answer: "a", Enabled: true, Hits: 2, Keywords: strPtr(`["退款"]`)},
		{ID: "qa_off", Question: "q", Answer: "a", Enabled: false, Hits: 99, Keywords: strPtr(`["退款"]`)},
	}
	hit := MatchKeywords(items, "我要退款")
	if hit == nil || hit.QaID != "qa_a" || hit.Score != 1 {
		t.Fatalf("hit = %+v", hit)
	}
	if _, err := database.Exec(`INSERT INTO knowledge_bases (id, workspace_id, name, qdrant_collection) VALUES ('kb1',1,'KB','kb_one')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO qa_items (id, kb_id, question, answer, enabled, keywords) VALUES ('qa_db','kb1','退款?','30天',1,'["退款"]')`); err != nil {
		t.Fatal(err)
	}
	dbHit, err := MatchForKB(ctx, database, "kb1", "我要退款")
	if err != nil || dbHit == nil || dbHit.QaID != "qa_db" {
		t.Fatalf("db hit = %+v err=%v", dbHit, err)
	}
	if !KeywordModeEnabled(&models.Agent{FallbackMode: " KEYWORD "}) {
		t.Fatal("keyword mode")
	}
}
