package chat

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/haoyiyin/basjoo/internal/models"
)

// MinutesPerDay is the number of minutes in a day.
const MinutesPerDay = 24 * 60

const weekDays = 7

type businessRange struct {
	day   int
	start int
	end   int
}

type businessConfig struct {
	tz     *time.Location
	ranges []businessRange
}

func normalizeNow(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now().UTC()
	}
	return now
}

func valueToInt(value any) (int, error) {
	switch v := value.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), nil
		}
		f, err := v.Float64()
		if err != nil {
			return 0, err
		}
		if f != f || f > 1e18 || f < -1e18 {
			return 0, fmt.Errorf("invalid number")
		}
		return int(f), nil
	case float64:
		if v != v {
			return 0, fmt.Errorf("invalid number")
		}
		return int(v), nil
	case float32:
		return int(v), nil
	case int:
		return v, nil
	case int8:
		return int(v), nil
	case int16:
		return int(v), nil
	case int32:
		return int(v), nil
	case int64:
		return int(v), nil
	case uint:
		return int(v), nil
	case uint8:
		return int(v), nil
	case uint16:
		return int(v), nil
	case uint32:
		return int(v), nil
	case uint64:
		return int(v), nil
	case bool:
		if v {
			return 1, nil
		}
		return 0, nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, fmt.Errorf("empty number")
		}
		i, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, err
		}
		return i, nil
	default:
		return 0, fmt.Errorf("unsupported value %T", value)
	}
}

func parseBusinessConfig(agent *models.Agent) *businessConfig {
	if agent == nil || agent.BusinessHours == nil {
		return nil
	}
	raw := strings.TrimSpace(*agent.BusinessHours)
	if raw == "" {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var parsed any
	if err := decoder.Decode(&parsed); err != nil {
		return nil
	}
	object, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}

	tzName, ok := object["timezone"].(string)
	if !ok || strings.TrimSpace(tzName) == "" {
		return nil
	}
	tz, err := time.LoadLocation(strings.TrimSpace(tzName))
	if err != nil {
		return nil
	}

	scheduleValue, exists := object["schedule"]
	if !exists || scheduleValue == nil {
		return nil
	}
	schedule, ok := scheduleValue.([]any)
	if !ok {
		return nil
	}
	if len(schedule) == 0 {
		return nil
	}

	ranges := make([]businessRange, 0, len(schedule))
	for _, rawEntry := range schedule {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			return nil
		}
		dayValue, hasDay := entry["day"]
		startValue, hasStart := entry["start"]
		endValue, hasEnd := entry["end"]
		if !hasDay || !hasStart || !hasEnd {
			return nil
		}
		day, err1 := valueToInt(dayValue)
		start, err2 := valueToInt(startValue)
		end, err3 := valueToInt(endValue)
		if err1 != nil || err2 != nil || err3 != nil {
			return nil
		}
		if day < 0 || day >= weekDays || start < 0 || start > MinutesPerDay || end < 0 || end > MinutesPerDay {
			return nil
		}
		ranges = append(ranges, businessRange{day: day, start: start, end: end})
	}
	if len(ranges) == 0 {
		return nil
	}
	return &businessConfig{tz: tz, ranges: ranges}
}

func isOpenAt(ranges []businessRange, weekday, minutes int) bool {
	for _, r := range ranges {
		if r.start < r.end {
			if weekday == r.day && minutes >= r.start && minutes < r.end {
				return true
			}
		} else {
			if weekday == r.day && minutes >= r.start {
				return true
			}
			if weekday == (r.day+1)%weekDays && minutes < r.end {
				return true
			}
		}
	}
	return false
}

// IsOnline reports whether the agent is inside its configured business hours.
// Missing, empty or malformed configuration means always online.
func IsOnline(agent *models.Agent, now time.Time) bool {
	cfg := parseBusinessConfig(agent)
	if cfg == nil {
		return true
	}
	local := normalizeNow(now).In(cfg.tz)
	minutes := local.Hour()*60 + local.Minute()
	goWeekday := int(local.Weekday())
	pyDay := (goWeekday + 6) % 7
	return isOpenAt(cfg.ranges, pyDay, minutes)
}

// localizeWall resolves a local wall-clock date + minutes in tz, choosing the
// earliest instant when a wall time is ambiguous (DST fold=0 behaviour).
func localizeWall(day time.Time, minutes int, tz *time.Location) time.Time {
	naive := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC).Add(time.Duration(minutes) * time.Minute)
	y, month, d := naive.Year(), naive.Month(), naive.Day()
	h, min := naive.Hour(), naive.Minute()
	naiveUnix := time.Date(y, month, d, h, min, 0, 0, time.UTC).Unix()

	probe := time.Date(y, month, d, 12, 0, 0, 0, tz)
	offsetSet := map[int]bool{}
	for _, delta := range []time.Duration{-48 * time.Hour, -24 * time.Hour, 0, 24 * time.Hour, 48 * time.Hour} {
		_, offset := probe.Add(delta).Zone()
		offsetSet[offset] = true
	}
	{
		_, offset := time.Date(y, month, d, h, min, 0, 0, tz).Zone()
		offsetSet[offset] = true
	}

	var valid []time.Time
	var all []time.Time
	for offset := range offsetSet {
		instant := time.Unix(naiveUnix-int64(offset), 0).In(tz)
		all = append(all, instant)
		if instant.Year() == y && instant.Month() == month && instant.Day() == d &&
			instant.Hour() == h && instant.Minute() == min {
			valid = append(valid, instant)
		}
	}
	candidates := valid
	if len(candidates) == 0 {
		candidates = all
	}
	earliest := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.Before(earliest) {
			earliest = candidate
		}
	}
	return earliest
}

// NextTransition returns the next instant IsOnline flips, in the agent's
// timezone, or nil when hours are not configured.
func NextTransition(agent *models.Agent, now time.Time) *time.Time {
	cfg := parseBusinessConfig(agent)
	if cfg == nil {
		return nil
	}
	moment := normalizeNow(now)
	local := moment.In(cfg.tz)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, cfg.tz)

	var best *time.Time
	for _, offset := range []int{-1, 0, 1, 2} {
		day := today.AddDate(0, 0, offset)
		for _, r := range cfg.ranges {
			for _, minutes := range []int{r.start, r.end} {
				candidate := localizeWall(day, minutes, cfg.tz)
				if candidate.After(moment) {
					if best == nil || candidate.Before(*best) {
						c := candidate
						best = &c
					}
				}
			}
		}
	}
	return best
}

// ConfigPayload returns the raw business_hours object for config:public, or
// nil when not configured / not a JSON object.
func ConfigPayload(agent *models.Agent) map[string]any {
	if agent == nil || agent.BusinessHours == nil {
		return nil
	}
	raw := strings.TrimSpace(*agent.BusinessHours)
	if raw == "" {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	object, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}
	return object
}

// AwayMessage returns the operator's away copy, or nil to use the default.
func AwayMessage(agent *models.Agent) *string {
	if agent == nil || agent.AwayMessage == nil {
		return nil
	}
	message := *agent.AwayMessage
	if strings.TrimSpace(message) == "" {
		return nil
	}
	return &message
}
