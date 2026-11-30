package gmailmcp

import (
	"sync"
	"time"
)

// DailyStandardLimit is Google Workspace MCP's free Standard Tier daily quota
// per project and product starting April 1, 2027.
const DailyStandardLimit = 5000

// ToolRequestWeight returns how many Standard Tier daily request units a tool
// consumes according to Google Workspace MCP's published usage-tier multipliers.
func ToolRequestWeight(tool string) int {
	switch tool {
	case "search_threads", "list_drafts":
		return 10
	default:
		return 1
	}
}

// AccountUsage tracks daily MCP call count and weighted Standard Tier units.
type AccountUsage struct {
	Calls            int            `json:"calls"`
	WeightedRequests int            `json:"weightedRequests"`
	ByTool           map[string]int `json:"byTool,omitempty"`
}

// UsageSnapshot summarizes UTC-day MCP usage per account and overall.
type UsageSnapshot struct {
	Date               string                  `json:"date"`
	DailyStandardLimit int                     `json:"dailyStandardLimit"`
	Accounts           map[string]AccountUsage `json:"accounts"`
	Total              AccountUsage            `json:"total"`
}

// UsageTracker counts upstream gmailmcp tool calls in memory per UTC day.
type UsageTracker struct {
	mu       sync.Mutex
	now      func() time.Time
	day      string
	accounts map[string]*accountBucket
}

type accountBucket struct {
	calls    int
	weighted int
	byTool   map[string]int
}

// NewUsageTracker constructs a daily UTC usage tracker.
func NewUsageTracker() *UsageTracker {
	return &UsageTracker{
		now:      time.Now,
		accounts: map[string]*accountBucket{},
	}
}

// Record increments call and weighted-request counts for accountKey and tool.
func (u *UsageTracker) Record(accountKey, tool string) {
	if u == nil {
		return
	}
	weight := ToolRequestWeight(tool)
	u.mu.Lock()
	defer u.mu.Unlock()

	day := u.now().UTC().Format("2006-01-02")
	if u.day != day {
		u.day = day
		u.accounts = map[string]*accountBucket{}
	}
	b := u.accounts[accountKey]
	if b == nil {
		b = &accountBucket{byTool: map[string]int{}}
		u.accounts[accountKey] = b
	}
	b.calls++
	b.weighted += weight
	b.byTool[tool]++
}

// Snapshot returns a copy of the current UTC day's counts.
func (u *UsageTracker) Snapshot() UsageSnapshot {
	if u == nil {
		return UsageSnapshot{DailyStandardLimit: DailyStandardLimit}
	}
	u.mu.Lock()
	defer u.mu.Unlock()

	day := u.now().UTC().Format("2006-01-02")
	if u.day != day {
		return UsageSnapshot{
			Date:               day,
			DailyStandardLimit: DailyStandardLimit,
			Accounts:           map[string]AccountUsage{},
		}
	}

	out := UsageSnapshot{
		Date:               day,
		DailyStandardLimit: DailyStandardLimit,
		Accounts:           make(map[string]AccountUsage, len(u.accounts)),
		Total:              AccountUsage{ByTool: map[string]int{}},
	}
	for k, b := range u.accounts {
		toolsCopy := make(map[string]int, len(b.byTool))
		for t, n := range b.byTool {
			toolsCopy[t] = n
			out.Total.ByTool[t] += n
		}
		out.Accounts[k] = AccountUsage{
			Calls:            b.calls,
			WeightedRequests: b.weighted,
			ByTool:           toolsCopy,
		}
		out.Total.Calls += b.calls
		out.Total.WeightedRequests += b.weighted
	}
	return out
}
