package store

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// --- usage telemetry ----------------------------------------------------

// RecordUsage inserts a usage event. An empty ID is generated, a non-positive
// CreatedAt is set to now, and a zero TotalTokens is derived from
// input + output + thought tokens. Negative counters and non-finite or negative
// costs are clamped so a single bad provider reading cannot poison the totals
// or make GET /api/usage fail to encode.
func (s *Store) RecordUsage(ev UsageEvent) error {
	id := ev.ID
	if strings.TrimSpace(id) == "" {
		id = newID("usg")
	}
	createdAt := ev.CreatedAt
	if createdAt <= 0 {
		createdAt = nowMillis()
	}
	input := sanitizeCount(ev.InputTokens)
	output := sanitizeCount(ev.OutputTokens)
	thought := sanitizeCount(ev.ThoughtTokens)
	cachedRead := sanitizeCount(ev.CachedReadTokens)
	cachedWrite := sanitizeCount(ev.CachedWriteTokens)
	contextUsed := sanitizeCount(ev.ContextUsed)
	contextSize := sanitizeCount(ev.ContextSize)
	total := sanitizeCount(ev.TotalTokens)
	if total == 0 {
		total = input + output + thought
	}

	if _, err := s.db.Exec(`INSERT INTO usage_events (
		id, thread_id, provider, model, input_tokens, output_tokens,
		cached_read_tokens, cached_write_tokens, thought_tokens, total_tokens,
		context_used, context_size, cost_usd, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, ev.ThreadID, ev.Provider, ev.Model, input, output,
		cachedRead, cachedWrite, thought, total,
		contextUsed, contextSize, sanitizeCost(ev.CostUSD), createdAt,
	); err != nil {
		return fmt.Errorf("store: record usage: %w", err)
	}
	return nil
}

// sanitizeCount clamps negative token counters to zero.
func sanitizeCount(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

// sanitizeCost clamps negative, NaN, and infinite costs to zero. SQLite accepts
// all of them, but encoding +Inf or NaN as JSON fails and permanently breaks
// GET /api/usage.
func sanitizeCost(value float64) float64 {
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

// UsageSummary aggregates usage events per provider for today (since local
// midnight), the last seven days, and all time in one grouped query.
func (s *Store) UsageSummary() (map[string]ProviderUsageSummary, error) {
	now := nowMillis()
	todayStart := startOfLocalDayMillis(now)
	weekStart := now - weekMillis

	query := `SELECT provider,
		COUNT(*),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN input_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN output_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN cached_read_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN cached_write_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN thought_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN cost_usd ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN input_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN output_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN cached_read_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN cached_write_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN thought_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN cost_usd ELSE 0 END), 0),
		COALESCE(SUM(input_tokens), 0),
		COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(cached_read_tokens), 0),
		COALESCE(SUM(cached_write_tokens), 0),
		COALESCE(SUM(thought_tokens), 0),
		COALESCE(SUM(total_tokens), 0),
		COALESCE(SUM(cost_usd), 0)
		FROM usage_events
		GROUP BY provider`
	args := make([]any, 0, 16)
	for i := 0; i < 2; i++ {
		since := weekStart
		if i == 0 {
			since = todayStart
		}
		for j := 0; j < 8; j++ {
			args = append(args, since)
		}
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: usage summary: %w", err)
	}
	defer rows.Close()

	summary := make(map[string]ProviderUsageSummary)
	for rows.Next() {
		var (
			provider string
			entry    ProviderUsageSummary
		)
		if err := rows.Scan(
			&provider, &entry.AllTime.Turns,
			&entry.Today.Turns, &entry.Today.InputTokens, &entry.Today.OutputTokens,
			&entry.Today.CachedReadTokens, &entry.Today.CachedWriteTokens, &entry.Today.ThoughtTokens,
			&entry.Today.TotalTokens, &entry.Today.CostUSD,
			&entry.Week.Turns, &entry.Week.InputTokens, &entry.Week.OutputTokens,
			&entry.Week.CachedReadTokens, &entry.Week.CachedWriteTokens, &entry.Week.ThoughtTokens,
			&entry.Week.TotalTokens, &entry.Week.CostUSD,
			&entry.AllTime.InputTokens, &entry.AllTime.OutputTokens,
			&entry.AllTime.CachedReadTokens, &entry.AllTime.CachedWriteTokens, &entry.AllTime.ThoughtTokens,
			&entry.AllTime.TotalTokens, &entry.AllTime.CostUSD,
		); err != nil {
			return nil, fmt.Errorf("store: scan usage summary: %w", err)
		}
		summary[provider] = entry
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate usage summary: %w", err)
	}
	return summary, nil
}

func startOfLocalDayMillis(now int64) int64 {
	t := time.UnixMilli(now).Local()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()).UnixMilli()
}

// weekMillis is the rolling window used by UsageSummary's week bucket.
const weekMillis int64 = 7 * 24 * 60 * 60 * 1000
