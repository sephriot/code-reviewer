package review

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/sephriot/code-reviewer/internal/db"
)

type tokenUsage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	Total      int64 `json:"total_tokens"`
}

func (u tokenUsage) total() int64 {
	if u.Total > 0 {
		return u.Total
	}
	return u.Input + u.Output + u.CacheRead + u.CacheWrite
}

type modelUsage struct {
	Input      int64 `json:"inputTokens"`
	Output     int64 `json:"outputTokens"`
	CacheRead  int64 `json:"cacheReadInputTokens"`
	CacheWrite int64 `json:"cacheCreationInputTokens"`
}

func readResultUsage(line []byte, usage *db.ReviewUsage) {
	var result struct {
		Model      string                `json:"model"`
		Effort     string                `json:"effort"`
		Models     map[string]modelUsage `json:"modelUsage"`
		Tokens     tokenUsage            `json:"usage"`
		CostUSD    *float64              `json:"total_cost_usd"`
		DurationMS int64                 `json:"duration_ms"`
	}
	if json.Unmarshal(line, &result) != nil {
		return
	}
	if result.Effort != "" {
		usage.Effort = result.Effort
	}
	if len(result.Models) > 0 {
		usage.Model = strings.Join(slices.Sorted(maps.Keys(result.Models)), ", ")
	} else if result.Model != "" {
		usage.Model = result.Model
	}
	usage.Tokens = result.Tokens.total()
	if usage.Tool == "Claude" || usage.Tokens == 0 {
		var total int64
		for _, m := range result.Models {
			total += m.Input + m.Output + m.CacheRead + m.CacheWrite
		}
		if total > 0 {
			usage.Tokens = total
		}
	}
	usage.CostUSD = result.CostUSD
	usage.DurationMS = result.DurationMS
}
