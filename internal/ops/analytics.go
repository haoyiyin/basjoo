package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/models"
)

// Analytics constants and catalogs.
const (
	DefaultRange = "7d"
)

var RangeDays = map[string]int{
	"24h": 1,
	"7d":  7,
	"30d": 30,
	"90d": 90,
}

var WindowLabels = map[string]string{
	"zh-CN": "vs 前 {days} 天",
	"en-US": "vs previous {days} days",
}

var CSVColumns = []string{
	"date",
	"sessions",
	"messages",
	"answered",
	"unanswered",
	"leads",
	"negative_feedback",
	"avg_confidence",
}

var FormulaPrefixes = []string{"=", "+", "-", "@"}

const UTF8BOM = "\ufeff"

// Window is one analysis window plus the equal-length preceding window.
type Window struct {
	Days          float64
	Start         time.Time
	End           time.Time
	PreviousStart time.Time
	PreviousEnd   time.Time
}

// AsDict projects the window to the wire dictionary.
func (w Window) AsDict() map[string]string {
	return map[string]string{
		"from":          formatPythonISO(w.Start),
		"to":            formatPythonISO(w.End),
		"previous_from": formatPythonISO(w.PreviousStart),
		"previous_to":   formatPythonISO(w.PreviousEnd),
	}
}

func utcMidnight(value time.Time) time.Time {
	value = value.UTC()
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, time.UTC)
}

// ResolveWindow turns a range token into current and previous windows aligned
// to UTC midnight.
func ResolveWindow(rangeKey string, now time.Time) (Window, error) {
	raw := rangeKey
	if raw == "" {
		raw = DefaultRange
	}
	key := strings.TrimSpace(raw)
	days, ok := RangeDays[key]
	if !ok {
		return Window{}, fmt.Errorf("unknown range: %q", rangeKey)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	today := utcMidnight(now)
	start := today.AddDate(0, 0, -(days - 1))
	end := today.AddDate(0, 0, 1)
	return Window{
		Days:          float64(days),
		Start:         start,
		End:           end,
		PreviousStart: start.AddDate(0, 0, -days),
		PreviousEnd:   start,
	}, nil
}

// WindowFromBounds builds a window and equal-length previous window from bounds.
func WindowFromBounds(start, end time.Time) (Window, error) {
	span := end.Sub(start)
	if span.Seconds() <= 0 {
		return Window{}, errors.New("`from` must be before `to`")
	}
	return Window{
		Days:          span.Seconds() / 86400,
		Start:         start,
		End:           end,
		PreviousStart: start.Add(-span),
		PreviousEnd:   start,
	}, nil
}

func localeKey(locale string) string {
	if strings.HasPrefix(strings.ToLower(locale), "zh") {
		return "zh-CN"
	}
	return "en-US"
}

func roundToEven(value float64, places int) float64 {
	factor := math.Pow(10, float64(places))
	return math.RoundToEven(value*factor) / factor
}

func prettyDays(days float64) string {
	if days == math.Trunc(days) {
		return strconv.FormatInt(int64(days), 10)
	}
	value := roundToEven(days, 1)
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// WindowLabel renders the comparison window in prose for the locale.
func WindowLabel(days float64, locale string) string {
	template := WindowLabels[localeKey(locale)]
	if math.Abs(days-1) < 1e-9 {
		template = strings.Replace(template, "{days} days", "{days} day", 1)
	}
	return strings.Replace(template, "{days}", prettyDays(days), 1)
}

// BuildTile is the single tile builder: current, previous, isFloat, label -> tile.
func BuildTile(current, previous float64, isFloat bool, label string) models.AnalyticsTile {
	_ = isFloat
	delta := roundToEven(current-previous, 4)
	tile := models.AnalyticsTile{
		Value:       current,
		Previous:    previous,
		Delta:       delta,
		WindowLabel: label,
	}
	if previous == 0 {
		if current == 0 {
			tile.DeltaKind = "none"
		} else {
			tile.DeltaKind = "new"
		}
		tile.DeltaPct = nil
		return tile
	}
	pct := roundToEven((current-previous)/previous*100, 1)
	tile.DeltaPct = &pct
	tile.DeltaKind = "pct"
	return tile
}

// FrozenMetric projects a tile onto the four keys contract C4 froze.
func FrozenMetric(tile models.AnalyticsTile) map[string]any {
	return map[string]any{
		"value":     tile.Value,
		"previous":  tile.Previous,
		"delta":     tile.Delta,
		"delta_pct": tile.DeltaPct,
	}
}

// Metrics is every number the console shows for one window.
type Metrics struct {
	Sessions             int      `json:"sessions"`
	WidgetOpens          int      `json:"widget_opens"`
	Conversations        int      `json:"conversations"`
	Visitors             int      `json:"visitors"`
	Messages             int      `json:"messages"`
	AIReplies            int      `json:"ai_replies"`
	Answered             int      `json:"answered"`
	Unanswered           int      `json:"unanswered"`
	Handoffs             int      `json:"handoffs"`
	Leads                int      `json:"leads"`
	NegativeFeedback     int      `json:"negative_feedback"`
	PositiveFeedbackRate float64  `json:"positive_feedback_rate"`
	AvgConfidence        *float64 `json:"avg_confidence"`
}

// DailyRow is one CSV / chart row.
type DailyRow struct {
	Date             string   `json:"date"`
	Sessions         int      `json:"sessions"`
	Messages         int      `json:"messages"`
	Answered         int      `json:"answered"`
	Unanswered       int      `json:"unanswered"`
	Leads            int      `json:"leads"`
	NegativeFeedback int      `json:"negative_feedback"`
	AvgConfidence    *float64 `json:"avg_confidence"`
}

func scopedIDs(ids []string) []string {
	if len(ids) == 0 {
		return []string{"__none__"}
	}
	return ids
}

func inTimeRange(value time.Time, start, end time.Time) bool {
	if value.IsZero() {
		return false
	}
	if !start.IsZero() && value.Before(start) {
		return false
	}
	if !end.IsZero() && !value.Before(end) {
		return false
	}
	return true
}

// CollectMetrics computes every metric for one window from existing rows.
func CollectMetrics(ctx context.Context, sqlDB *sql.DB, agentIDs []string, start, end time.Time) (Metrics, error) {
	metrics := Metrics{}
	if sqlDB == nil {
		return metrics, errors.New("nil database")
	}
	ids := scopedIDs(agentIDs)
	placeholders := placeholders(len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}

	sessionRows, err := sqlDB.QueryContext(ctx, fmt.Sprintf(`SELECT id, visitor_id, status, mode, human_replied_at, created_at FROM chat_sessions WHERE agent_id IN (%s)`, placeholders), args...)
	if err != nil {
		return metrics, err
	}
	sessionInWindow := map[string]bool{}
	visitors := map[string]bool{}
	for sessionRows.Next() {
		var id string
		var visitorID sql.NullString
		var status, mode string
		var humanRepliedAt models.NullFlexTime
		var createdAt models.FlexTime
		if err := sessionRows.Scan(&id, &visitorID, &status, &mode, &humanRepliedAt, &createdAt); err != nil {
			sessionRows.Close()
			return metrics, err
		}
		if !inTimeRange(createdAt.Time, start, end) {
			continue
		}
		sessionInWindow[id] = true
		metrics.Sessions++
		if visitorID.Valid && visitorID.String != "" {
			visitors[visitorID.String] = true
		}
		if (humanRepliedAt.Valid && !humanRepliedAt.Time.IsZero()) || status == "taken_over" || mode == "human" {
			metrics.Handoffs++
		}
	}
	if err := sessionRows.Err(); err != nil {
		sessionRows.Close()
		return metrics, err
	}
	sessionRows.Close()
	metrics.WidgetOpens = metrics.Sessions
	metrics.Visitors = len(visitors)

	conversationSet := map[string]bool{}
	positive := 0
	rated := 0
	confidenceSum := 0.0
	confidenceCount := 0
	messageRows, err := sqlDB.QueryContext(ctx, fmt.Sprintf(`
		SELECT m.session_id, m.role, m.sender_type, m.is_unanswered, m.rating, m.confidence, m.created_at
		FROM chat_messages m
		JOIN chat_sessions s ON s.id = m.session_id
		WHERE s.agent_id IN (%s)`, placeholders), args...)
	if err != nil {
		return metrics, err
	}
	for messageRows.Next() {
		var sessionID, role string
		var senderType sql.NullString
		var isUnanswered bool
		var rating sql.NullInt64
		var confidence sql.NullFloat64
		var createdAt models.FlexTime
		if err := messageRows.Scan(&sessionID, &role, &senderType, &isUnanswered, &rating, &confidence, &createdAt); err != nil {
			messageRows.Close()
			return metrics, err
		}
		if role == "user" && sessionInWindow[sessionID] {
			conversationSet[sessionID] = true
		}
		if !inTimeRange(createdAt.Time, start, end) {
			continue
		}
		metrics.Messages++
		if role == "assistant" {
			if !senderType.Valid || senderType.String != "human" {
				metrics.AIReplies++
			}
			if isUnanswered {
				metrics.Unanswered++
			} else {
				metrics.Answered++
			}
			if confidence.Valid {
				confidenceSum += confidence.Float64
				confidenceCount++
			}
		}
		if rating.Valid {
			if rating.Int64 == -1 {
				metrics.NegativeFeedback++
			}
			if rating.Int64 == 1 {
				positive++
			}
			if rating.Int64 == 1 || rating.Int64 == -1 {
				rated++
			}
		}
	}
	if err := messageRows.Err(); err != nil {
		messageRows.Close()
		return metrics, err
	}
	messageRows.Close()
	metrics.Conversations = len(conversationSet)
	if rated > 0 {
		metrics.PositiveFeedbackRate = roundToEven(float64(positive)/float64(rated), 4)
	}
	if confidenceCount > 0 {
		avg := roundToEven(confidenceSum/float64(confidenceCount), 4)
		metrics.AvgConfidence = &avg
	}

	leadRows, err := sqlDB.QueryContext(ctx, fmt.Sprintf(`SELECT created_at FROM leads WHERE agent_id IN (%s)`, placeholders), args...)
	if err != nil {
		return metrics, err
	}
	for leadRows.Next() {
		var createdAt models.FlexTime
		if err := leadRows.Scan(&createdAt); err != nil {
			leadRows.Close()
			return metrics, err
		}
		if inTimeRange(createdAt.Time, start, end) {
			metrics.Leads++
		}
	}
	if err := leadRows.Err(); err != nil {
		leadRows.Close()
		return metrics, err
	}
	leadRows.Close()
	return metrics, nil
}

// DailySeries returns one zero-filled row per day of the window.
func DailySeries(ctx context.Context, sqlDB *sql.DB, agentIDs []string, start, end time.Time) ([]DailyRow, error) {
	if sqlDB == nil {
		return nil, errors.New("nil database")
	}
	ids := scopedIDs(agentIDs)
	placeholders := placeholders(len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}

	sessionsByDay := map[string]int{}
	rows, err := sqlDB.QueryContext(ctx, fmt.Sprintf(`SELECT created_at FROM chat_sessions WHERE agent_id IN (%s)`, placeholders), args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var createdAt models.FlexTime
		if err := rows.Scan(&createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		if inTimeRange(createdAt.Time, start, end) {
			sessionsByDay[createdAt.Time.UTC().Format("2006-01-02")]++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	leadsByDay := map[string]int{}
	rows, err = sqlDB.QueryContext(ctx, fmt.Sprintf(`SELECT created_at FROM leads WHERE agent_id IN (%s)`, placeholders), args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var createdAt models.FlexTime
		if err := rows.Scan(&createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		if inTimeRange(createdAt.Time, start, end) {
			leadsByDay[createdAt.Time.UTC().Format("2006-01-02")]++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	messagesByDay := map[string]int{}
	answeredByDay := map[string]int{}
	unansweredByDay := map[string]int{}
	negativeByDay := map[string]int{}
	confidenceSum := map[string]float64{}
	confidenceCount := map[string]int{}
	rows, err = sqlDB.QueryContext(ctx, fmt.Sprintf(`
		SELECT m.role, m.is_unanswered, m.rating, m.confidence, m.created_at
		FROM chat_messages m
		JOIN chat_sessions s ON s.id = m.session_id
		WHERE s.agent_id IN (%s)`, placeholders), args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var role string
		var isUnanswered bool
		var rating sql.NullInt64
		var confidence sql.NullFloat64
		var createdAt models.FlexTime
		if err := rows.Scan(&role, &isUnanswered, &rating, &confidence, &createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		if !inTimeRange(createdAt.Time, start, end) {
			continue
		}
		key := createdAt.Time.UTC().Format("2006-01-02")
		messagesByDay[key]++
		if isUnanswered {
			unansweredByDay[key]++
		}
		if rating.Valid && rating.Int64 == -1 {
			negativeByDay[key]++
		}
		if role == "assistant" && !isUnanswered {
			answeredByDay[key]++
		}
		if confidence.Valid {
			confidenceSum[key] += confidence.Float64
			confidenceCount[key]++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	result := make([]DailyRow, 0)
	cursor := start.UTC()
	cursor = time.Date(cursor.Year(), cursor.Month(), cursor.Day(), 0, 0, 0, 0, time.UTC)
	lastInstant := end.Add(-time.Microsecond).UTC()
	last := time.Date(lastInstant.Year(), lastInstant.Month(), lastInstant.Day(), 0, 0, 0, 0, time.UTC)
	for !cursor.After(last) {
		key := cursor.Format("2006-01-02")
		row := DailyRow{
			Date:             key,
			Sessions:         sessionsByDay[key],
			Messages:         messagesByDay[key],
			Answered:         answeredByDay[key],
			Unanswered:       unansweredByDay[key],
			Leads:            leadsByDay[key],
			NegativeFeedback: negativeByDay[key],
		}
		if confidenceCount[key] > 0 {
			avg := roundToEven(confidenceSum[key]/float64(confidenceCount[key]), 4)
			row.AvgConfidence = &avg
		}
		result = append(result, row)
		cursor = cursor.AddDate(0, 0, 1)
	}
	return result, nil
}

// OutcomeSplit returns the classifier verdicts split four ways.
func OutcomeSplit(ctx context.Context, sqlDB *sql.DB, agentIDs []string, start, end time.Time) (models.OutcomeSplit, error) {
	split := models.OutcomeSplit{}
	if sqlDB == nil {
		return split, errors.New("nil database")
	}
	ids := scopedIDs(agentIDs)
	placeholders := placeholders(len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	counts := map[string]int{}
	for _, outcome := range Outcomes {
		counts[outcome] = 0
	}
	rows, err := sqlDB.QueryContext(ctx, fmt.Sprintf(`SELECT status, outcome, created_at FROM chat_sessions WHERE agent_id IN (%s)`, placeholders), args...)
	if err != nil {
		return split, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var outcome sql.NullString
		var createdAt models.FlexTime
		if err := rows.Scan(&status, &outcome, &createdAt); err != nil {
			return split, err
		}
		if !inTimeRange(createdAt.Time, start, end) {
			continue
		}
		if status == "closed" || status == "resolved" {
			split.Total++
		}
		if outcome.Valid {
			if _, known := counts[outcome.String]; known {
				counts[outcome.String]++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return split, err
	}
	split.Resolved = counts["resolved"]
	split.Abandoned = counts["abandoned"]
	split.Escalated = counts["escalated"]
	split.NoAnswer = counts["no-answer"]
	split.Classified = split.Resolved + split.Abandoned + split.Escalated + split.NoAnswer
	if split.Total > split.Classified {
		split.Unclassified = split.Total - split.Classified
	} else {
		split.Unclassified = 0
	}
	return split, nil
}

func asciiLower(value string) string {
	var builder strings.Builder
	builder.Grow(len(value))
	for _, r := range value {
		if r >= 'A' && r <= 'Z' {
			r = r + ('a' - 'A')
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

func normalizeQuestionSQL(value string) string {
	text := asciiLower(strings.Trim(value, " "))
	text = strings.ReplaceAll(text, "\t", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	text = strings.ReplaceAll(text, "\r", " ")
	for i := 0; i < 8; i++ {
		text = strings.ReplaceAll(text, "  ", " ")
	}
	return strings.Trim(text, " ")
}

type unansweredGroup struct {
	key         string
	occurrences int
	maxMessage  int64
	lastSeen    time.Time
	lastSeenSet bool
	sample      sql.NullString
}

// TopUnanswered returns the most-asked unanswered questions.
func TopUnanswered(ctx context.Context, sqlDB *sql.DB, agentIDs []string, start, end time.Time, limit int) ([]models.TopUnansweredItem, error) {
	if sqlDB == nil {
		return nil, errors.New("nil database")
	}
	if limit <= 0 {
		limit = 5
	}
	ids := scopedIDs(agentIDs)
	placeholders := placeholders(len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := sqlDB.QueryContext(ctx, fmt.Sprintf(`
		SELECT m.id, m.session_id, m.created_at
		FROM chat_messages m
		JOIN chat_sessions s ON s.id = m.session_id
		WHERE s.agent_id IN (%s) AND m.role = 'assistant' AND m.is_unanswered = 1`, placeholders), args...)
	if err != nil {
		return nil, err
	}
	type assistantRow struct {
		id        int64
		sessionID string
		createdAt time.Time
	}
	assistants := make([]assistantRow, 0)
	for rows.Next() {
		var item assistantRow
		var createdAt models.FlexTime
		if err := rows.Scan(&item.id, &item.sessionID, &createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		item.createdAt = createdAt.Time
		assistants = append(assistants, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	groups := map[string]*unansweredGroup{}
	for _, assistant := range assistants {
		if !inTimeRange(assistant.createdAt, start, end) {
			continue
		}
		var prior sql.NullString
		err := sqlDB.QueryRowContext(ctx, `SELECT content FROM chat_messages WHERE session_id = ? AND role = 'user' AND id < ? ORDER BY id DESC LIMIT 1`, assistant.sessionID, assistant.id).Scan(&prior)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		key := ""
		if prior.Valid {
			key = normalizeQuestionSQL(prior.String)
		}
		group := groups[key]
		if group == nil {
			group = &unansweredGroup{key: key}
			groups[key] = group
		}
		group.occurrences++
		if assistant.id > group.maxMessage {
			group.maxMessage = assistant.id
		}
		if !assistant.createdAt.IsZero() && (!group.lastSeenSet || assistant.createdAt.After(group.lastSeen)) {
			group.lastSeen = assistant.createdAt
			group.lastSeenSet = true
		}
		if prior.Valid && (!group.sample.Valid || prior.String > group.sample.String) {
			group.sample = prior
		}
	}

	ordered := make([]*unansweredGroup, 0, len(groups))
	for _, group := range groups {
		ordered = append(ordered, group)
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].occurrences != ordered[j].occurrences {
			return ordered[i].occurrences > ordered[j].occurrences
		}
		return ordered[i].maxMessage > ordered[j].maxMessage
	})
	if len(ordered) > limit {
		ordered = ordered[:limit]
	}
	result := make([]models.TopUnansweredItem, 0, len(ordered))
	for _, group := range ordered {
		if group.key == "" {
			continue
		}
		question := group.key
		if group.sample.Valid && group.sample.String != "" {
			question = group.sample.String
		}
		question = strings.TrimSpace(question)
		messageID := group.maxMessage
		item := models.TopUnansweredItem{
			Question:    question,
			Occurrences: group.occurrences,
			MessageID:   &messageID,
		}
		if group.lastSeenSet {
			item.LastSeen = models.NullFlexTime{Time: group.lastSeen, Valid: true}
		}
		result = append(result, item)
	}
	return result, nil
}

// FunnelSummary computes the open -> conversation -> lead funnel.
func FunnelSummary(m Metrics) models.AnalyticsFunnel {
	funnel := models.AnalyticsFunnel{
		Opens:         m.WidgetOpens,
		Conversations: m.Conversations,
		Leads:         m.Leads,
	}
	if m.WidgetOpens > 0 {
		funnel.ConversationRate = roundToEven(float64(m.Conversations)/float64(m.WidgetOpens), 4)
	}
	if m.Conversations > 0 {
		funnel.LeadRate = roundToEven(float64(m.Leads)/float64(m.Conversations), 4)
	}
	return funnel
}

// CSVCell escapes formula-prefixed cells with a leading apostrophe.
func CSVCell(val string) string {
	if strings.HasPrefix(val, "'") {
		return val
	}
	if val != "" {
		first := val[:1]
		for _, prefix := range FormulaPrefixes {
			if first == prefix {
				return "'" + val
			}
		}
	}
	return val
}

func pythonFloatString(value float64) string {
	text := strconv.FormatFloat(value, 'g', -1, 64)
	if !strings.ContainsAny(text, ".eE") {
		text += ".0"
	}
	return text
}

// BuildCSV renders the frozen columns as CRLF CSV with a UTF-8 BOM.
func BuildCSV(rows []DailyRow) string {
	var builder strings.Builder
	builder.WriteString(UTF8BOM)
	builder.WriteString(strings.Join(CSVColumns, ","))
	builder.WriteString("\r\n")
	for _, row := range rows {
		values := []string{
			row.Date,
			strconv.Itoa(row.Sessions),
			strconv.Itoa(row.Messages),
			strconv.Itoa(row.Answered),
			strconv.Itoa(row.Unanswered),
			strconv.Itoa(row.Leads),
			strconv.Itoa(row.NegativeFeedback),
		}
		if row.AvgConfidence != nil {
			values = append(values, pythonFloatString(*row.AvgConfidence))
		} else {
			values = append(values, "")
		}
		for i, value := range values {
			values[i] = CSVCell(value)
		}
		builder.WriteString(strings.Join(values, ","))
		builder.WriteString("\r\n")
	}
	return builder.String()
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimRight(strings.Repeat("?,", n), ",")
}
