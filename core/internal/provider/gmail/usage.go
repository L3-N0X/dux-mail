package gmail

import (
	"sync"
	"time"

	"github.com/arqueon/dux-mail/core/models"
)

const (
	usageBucketLight   = "light"
	usageBucketMedium  = "medium"
	usageBucketPremium = "premium"
)

type usageTracker struct {
	mu       sync.Mutex
	now      func() time.Time
	date     string
	accounts map[string]models.AccountAPIUsage
	total    models.AccountAPIUsage
}

var dailyUsage = newUsageTracker(time.Now)

func newUsageTracker(now func() time.Time) *usageTracker {
	return &usageTracker{
		now:      now,
		accounts: map[string]models.AccountAPIUsage{},
	}
}

func (u *usageTracker) rolloverLocked() {
	day := u.now().UTC().Format("2006-01-02")
	if u.date == day {
		return
	}
	u.date = day
	u.accounts = map[string]models.AccountAPIUsage{}
	u.total = models.AccountAPIUsage{}
}

func addUsageBucket(dst *models.AccountAPIUsage, bucket string) {
	switch bucket {
	case usageBucketLight:
		dst.Light++
	case usageBucketMedium:
		dst.Medium++
	case usageBucketPremium:
		dst.Premium++
	default:
		return
	}
	dst.Total++
}

func (u *usageTracker) record(accountID, bucket string) {
	if accountID == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rolloverLocked()
	acct := u.accounts[accountID]
	addUsageBucket(&acct, bucket)
	u.accounts[accountID] = acct
	addUsageBucket(&u.total, bucket)
}

func (u *usageTracker) snapshot() *models.APIUsageStats {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rolloverLocked()
	accounts := make(map[string]models.AccountAPIUsage, len(u.accounts))
	for id, stats := range u.accounts {
		accounts[id] = stats
	}
	return &models.APIUsageStats{
		Date:     u.date,
		Accounts: accounts,
		Total:    u.total,
	}
}

func (u *usageTracker) reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.date = ""
	u.accounts = map[string]models.AccountAPIUsage{}
	u.total = models.AccountAPIUsage{}
}

// RecordUsage increments the daily request counter for accountID and bucket
// ("light", "medium", or "premium"). Empty account IDs are ignored.
func RecordUsage(accountID, bucket string) {
	dailyUsage.record(accountID, bucket)
}

// UsageSnapshot returns the current UTC daily Gmail API usage counters.
func UsageSnapshot() *models.APIUsageStats {
	return dailyUsage.snapshot()
}

func resetUsageForTest() {
	dailyUsage.reset()
}
