package engine

import (
	"df3/internal/strict"
	"encoding/json"
	"math"
	"strings"
	"time"
)

// Provider windows describe consumption. The smallest remaining window
// governs routing. Session tokens, credit balances and VM minutes have no
// conversion to subscription headroom.
type usageWindow struct {
	Used    *float64 `json:"usedPercent"`
	Percent *float64
	Legacy  *float64 `json:"usagePercent"`
	Resets  string   `json:"resetsAt"`
}

func usagePercent(raw []byte, provider string, now time.Time) (int, bool) {
	var root map[string]json.RawMessage
	if strict.Decode(raw, &root) != nil || root == nil {
		return 0, false
	}
	keys := map[string][]string{
		"codex":       {"codex", "openai-codex"},
		"agy":         {"agy", "antigravity"},
		"devin":       {"devin", "devin-pro", "acp-devin"},
		"opencode":    {"opencode", "opencode-go"},
		"opencode-go": {"opencode-go", "opencode"},
		"pi":          {"pi"},
	}
	for _, id := range keys[provider] {
		if v, ok := root[id]; ok {
			raw = v
			break
		}
	}
	var data struct {
		Status                                  string
		At                                      int64
		Windows                                 []usageWindow
		QuotaPct                                *float64
		Usage                                   map[string]usageWindow
		RollingUsage, WeeklyUsage, MonthlyUsage *usageWindow
	}
	if strict.Decode(raw, &data) != nil || (data.Status != "" && data.Status != "ok") || data.At != 0 && (data.At > now.UnixMilli() || data.At <= now.Add(-5*time.Minute).UnixMilli()) {
		return 0, false
	}
	left := 101
	add := func(used *float64, reset string) bool {
		if used == nil || *used < 0 || *used > 100 {
			return false
		}
		if reset != "" {
			until, err := time.Parse(time.RFC3339, reset)
			if err != nil || !until.After(now) {
				return false
			}
		}
		left = min(left, int(math.Floor(100-*used)))
		return true
	}
	if provider == "opencode-go" {
		// Paid OpenCode Go requires all three named windows (rolling, weekly,
		// monthly) via either the modern usage map or the legacy window fields.
		// Partial subsets and quotaPct/windows[]-only payloads fail closed.
		named := map[string]usageWindow{}
		for name, w := range data.Usage {
			switch strings.ToLower(name) {
			case "rolling", "weekly", "monthly":
				named[strings.ToLower(name)] = w
			}
		}
		modernPresent := len(named) > 0
		modernOK := modernPresent
		if modernPresent {
			for _, name := range []string{"rolling", "weekly", "monthly"} {
				w, ok := named[name]
				if !ok || !add(w.Percent, w.Resets) {
					modernOK = false
					break
				}
			}
			if !modernOK {
				return 0, false
			}
		}
		legacyPresent := data.RollingUsage != nil || data.WeeklyUsage != nil || data.MonthlyUsage != nil
		legacyOK := legacyPresent
		if legacyPresent {
			for _, w := range []*usageWindow{data.RollingUsage, data.WeeklyUsage, data.MonthlyUsage} {
				if w == nil || !add(w.Legacy, w.Resets) {
					legacyOK = false
					break
				}
			}
			if !legacyOK {
				return 0, false
			}
		}
		if !modernOK && !legacyOK {
			return 0, false
		}
		return left, left <= 100
	}
	if data.QuotaPct != nil && !add(data.QuotaPct, "") {
		return 0, false
	}
	for _, w := range data.Windows {
		if !add(w.Used, w.Resets) {
			return 0, false
		}
	}
	if provider == "opencode" {
		for name, w := range data.Usage {
			switch strings.ToLower(name) {
			case "rolling", "weekly", "monthly":
				if !add(w.Percent, w.Resets) {
					return 0, false
				}
			}
		}
		for _, w := range []*usageWindow{data.RollingUsage, data.WeeklyUsage, data.MonthlyUsage} {
			if w != nil && !add(w.Legacy, w.Resets) {
				return 0, false
			}
		}
	}
	return left, left <= 100
}
