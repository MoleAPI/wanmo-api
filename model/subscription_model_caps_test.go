package model

import (
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

type wave3SubscriptionPlan struct {
	Id int `json:"id"`

	// TierKey is a stable storefront identifier. Empty keeps legacy plans
	// compatible with clients that still infer an order from the list.
	TierKey string `json:"tier_key" gorm:"type:varchar(32);default:''"`

	Title    string `json:"title" gorm:"type:varchar(128);not null"`
	Subtitle string `json:"subtitle" gorm:"type:varchar(255);default:''"`

	// Display money amount (follow existing code style: float64 for money)
	PriceAmount float64 `json:"price_amount" gorm:"type:decimal(10,6);not null;default:0"`
	Currency    string  `json:"currency" gorm:"type:varchar(8);not null;default:'USD'"`

	DurationUnit  string `json:"duration_unit" gorm:"type:varchar(16);not null;default:'month'"`
	DurationValue int    `json:"duration_value" gorm:"type:int;not null;default:1"`
	CustomSeconds int64  `json:"custom_seconds" gorm:"type:bigint;not null;default:0"`

	Enabled   bool `json:"enabled" gorm:"default:true"`
	SortOrder int  `json:"sort_order" gorm:"type:int;default:0"`

	AllowBalancePay *bool `json:"allow_balance_pay"`

	// Allow falling back to wallet balance after subscription quota is exhausted (empty = true)
	AllowWalletOverflow *bool `json:"allow_wallet_overflow"`

	StripePriceId         string `json:"stripe_price_id" gorm:"type:varchar(128);default:''"`
	CreemProductId        string `json:"creem_product_id" gorm:"type:varchar(128);default:''"`
	WaffoPancakeProductId string `json:"waffo_pancake_product_id" gorm:"type:varchar(128);default:''"`
	NowPaymentsPlanId     string `json:"nowpayments_plan_id" gorm:"type:varchar(128);default:''"`

	// Max purchases per user (0 = unlimited)
	MaxPurchasePerUser int `json:"max_purchase_per_user" gorm:"type:int;default:0"`

	// Upgrade user group after purchase (empty = no change)
	UpgradeGroup string `json:"upgrade_group" gorm:"type:varchar(64);default:''"`

	// Downgrade user group on expiry (empty = revert to the group held before purchase)
	DowngradeGroup string `json:"downgrade_group" gorm:"type:varchar(64);default:''"`

	// Percent shaved off the free-model rate-limit window while subscribed
	// (0 = none, 100 = no wait). Shares one field on the user with the Discord
	// server-tag perk, so the higher of the two applies.
	FreeRateLimitWindowPct int `json:"free_rate_limit_window_pct" gorm:"type:int;default:0"`

	// Total quota (amount in quota units, 0 = unlimited)
	TotalAmount int64 `json:"total_amount" gorm:"type:bigint;not null;default:0"`

	// Quota reset period for plan
	QuotaResetPeriod        string `json:"quota_reset_period" gorm:"type:varchar(16);default:'never'"`
	QuotaResetCustomSeconds int64  `json:"quota_reset_custom_seconds" gorm:"type:bigint;default:0"`

	CreatedAt int64 `json:"created_at" gorm:"bigint"`
	UpdatedAt int64 `json:"updated_at" gorm:"bigint"`
}

type wave3UserSubscription struct {
	Id     int `json:"id"`
	UserId int `json:"user_id" gorm:"index;index:idx_user_sub_active,priority:1"`
	PlanId int `json:"plan_id" gorm:"index"`

	AmountTotal int64 `json:"amount_total" gorm:"type:bigint;not null;default:0"`
	AmountUsed  int64 `json:"amount_used" gorm:"type:bigint;not null;default:0"`

	StartTime int64  `json:"start_time" gorm:"bigint"`
	EndTime   int64  `json:"end_time" gorm:"bigint;index;index:idx_user_sub_active,priority:3"`
	Status    string `json:"status" gorm:"type:varchar(32);index;index:idx_user_sub_active,priority:2"` // active/expired/cancelled

	Source string `json:"source" gorm:"type:varchar(32);default:'order'"` // order/admin/balance/creem_renewal

	// Creem's own subscription id (sub_XXXX). Empty on wallet, admin and legacy
	// rows: only a subscription Creem bills carries one, and it is what ties a
	// Creem lifecycle event to the row it is actually about.
	ProviderSubscriptionId string `json:"-" gorm:"type:varchar(64);default:'';index"`

	LastResetTime int64 `json:"last_reset_time" gorm:"type:bigint;default:0"`
	NextResetTime int64 `json:"next_reset_time" gorm:"type:bigint;default:0;index"`

	UpgradeGroup  string `json:"upgrade_group" gorm:"type:varchar(64);default:''"`
	PrevUserGroup string `json:"prev_user_group" gorm:"type:varchar(64);default:''"`

	// Downgrade target group on expiry (snapshot from plan; empty = revert to PrevUserGroup)
	DowngradeGroup string `json:"downgrade_group" gorm:"type:varchar(64);default:''"`

	// Whether wallet fallback is allowed after this subscription's quota is exhausted (snapshot from plan)
	AllowWalletOverflow bool `json:"allow_wallet_overflow"`

	CreatedAt int64 `json:"created_at" gorm:"bigint"`
	UpdatedAt int64 `json:"updated_at" gorm:"bigint"`
}

type wave3SubscriptionPreConsumeRecord struct {
	Id                 int    `json:"id"`
	RequestId          string `json:"request_id" gorm:"type:varchar(64);uniqueIndex"`
	UserId             int    `json:"user_id" gorm:"index"`
	UserSubscriptionId int    `json:"user_subscription_id" gorm:"index"`
	PreConsumed        int64  `json:"pre_consumed" gorm:"type:bigint;not null;default:0"`
	Status             string `json:"status" gorm:"type:varchar(32);index"` // consumed/refunded
	CreatedAt          int64  `json:"created_at" gorm:"bigint"`
	UpdatedAt          int64  `json:"updated_at" gorm:"bigint;index"`
}

func TestSubscriptionModelCapsMatching(t *testing.T) {
	caps, err := ParseSubscriptionModelCaps(`[ {"cap_key":"default","models":["*"],"max_quota":0},{"cap_key":"prefix","models":["gpt-*"],"max_quota":100},{"cap_key":"long","models":["gpt-5*"],"max_quota":50},{"cap_key":"exact","models":["gpt-5"],"max_quota":25}]`)
	require.NoError(t, err)
	for _, tc := range []struct{ model, key string }{{"other", "default"}, {"gpt-4", "prefix"}, {"gpt-5-mini", "long"}, {"gpt-5", "exact"}} {
		assert.Equal(t, tc.key, MatchSubscriptionModelCap(caps, tc.model).CapKey)
	}
	for _, value := range []string{`[{"cap_key":"Upper","models":["*"]}]`, `null`, `{}`, `[{"cap_key":"x","models":["*"],"max_quota":-1}]`, `[{"cap_key":"x","models":["x*y"]}]`, `[{"cap_key":"x","models":["*"]},{"cap_key":"y","models":["*"]}]`} {
		_, err := ParseSubscriptionModelCaps(value)
		require.Error(t, err)
	}
	caps, err = ParseSubscriptionModelCaps("")
	require.NoError(t, err)
	assert.Nil(t, MatchSubscriptionModelCap(caps, "x"))
}

func TestSubscriptionCapsDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "caps.db"))
			case "mysql":
				if os.Getenv("TEST_MYSQL_DSN") == "" {
					t.Skip("TEST_MYSQL_DSN not configured")
				}
				driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
			case "postgres":
				if os.Getenv("TEST_POSTGRES_DSN") == "" {
					t.Skip("TEST_POSTGRES_DSN not configured")
				}
				driver = postgres.Open(os.Getenv("TEST_POSTGRES_DSN"))
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "wave4_"}})
			require.NoError(t, err)
			var version string
			versionQuery := "SELECT VERSION()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("database=%s version=%s", dialect, version)
			previous := DB
			DB = db
			t.Cleanup(func() {
				DB = previous
				common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
				_ = PurgeSubscriptionPlanCache()
			})
			common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			if dialect != "sqlite" {
				sqlDB.SetMaxOpenConns(8)
			}
			tables := []any{&SubscriptionPlan{}, &UserSubscription{}, &SubscriptionPreConsumeRecord{}, &UserSubscriptionModelUsage{}, &User{}}
			for _, table := range tables {
				require.NoError(t, db.Migrator().DropTable(table))
			}
			t.Cleanup(func() {
				for _, table := range tables {
					_ = db.Migrator().DropTable(table)
				}
				_ = sqlDB.Close()
			})
			// Upgrade the exact Wave-3 structs, preserving a representative allowance and its usage.
			require.NoError(t, db.Table("wave4_subscription_plans").AutoMigrate(&wave3SubscriptionPlan{}))
			require.NoError(t, db.Table("wave4_user_subscriptions").AutoMigrate(&wave3UserSubscription{}))
			require.NoError(t, db.Table("wave4_subscription_pre_consume_records").AutoMigrate(&wave3SubscriptionPreConsumeRecord{}))
			require.NoError(t, db.Table("wave4_subscription_plans").Create(&wave3SubscriptionPlan{Id: 1, Title: "Legacy", DurationUnit: "month", DurationValue: 1}).Error)
			now := common.GetTimestamp()
			require.NoError(t, db.Table("wave4_user_subscriptions").Create(&wave3UserSubscription{Id: 1, UserId: 1, PlanId: 1, AmountTotal: 100, AmountUsed: 7, StartTime: now, EndTime: now + 86400, Status: "active", AllowWalletOverflow: true}).Error)
			for range 2 {
				require.NoError(t, db.AutoMigrate(tables...))
			}
			var old UserSubscription
			require.NoError(t, db.First(&old, 1).Error)
			assert.EqualValues(t, 7, old.AmountUsed)
			assert.Empty(t, old.ModelCapsJSON)
			_, err = PreConsumeUserSubscription("legacy", 1, "gpt", 0, 3)
			require.NoError(t, err)
			require.NoError(t, RefundSubscriptionPreConsume("legacy"))
			require.NoError(t, db.First(&old, 1).Error)
			assert.EqualValues(t, 7, old.AmountUsed)
			caps := `[{"cap_key":"gpt","label":"GPT","models":["*"],"max_quota":20,"max_requests":2,"overflow_policy":"wallet"}]`
			plan := SubscriptionPlan{Id: 2, Title: "Capped", ModelCapsJSON: caps, QuotaResetPeriod: "daily"}
			require.NoError(t, db.Create(&plan).Error)
			sub := UserSubscription{Id: 2, UserId: 2, PlanId: 2, AmountTotal: 30, ModelCapsJSON: caps, StartTime: now, LastResetTime: now, EndTime: now + 864000, NextResetTime: now + 86400, Status: "active", AllowWalletOverflow: true}
			require.NoError(t, db.Create(&sub).Error)
			require.NoError(t, db.Create(&User{Id: 2, Username: "cap-user", Quota: 100}).Error)
			_, err = PreConsumeUserSubscription("first", 2, "gpt", 0, 10)
			require.NoError(t, err)
			require.NoError(t, AdjustSubscriptionRequest("first", 5))
			require.NoError(t, AdjustSubscriptionRequest("first", -3))
			_, err = PreConsumeUserSubscription("second", 2, "gpt", 0, 8)
			require.NoError(t, err)
			summaries, err := GetAllActiveUserSubscriptions(2)
			require.NoError(t, err)
			require.Len(t, summaries, 1)
			require.Len(t, summaries[0].Subscription.ModelCaps, 1)
			assert.EqualValues(t, 20, summaries[0].Subscription.ModelCaps[0].QuotaUsed)
			assert.EqualValues(t, 2, summaries[0].Subscription.ModelCaps[0].RequestCount)
			assert.EqualValues(t, now+86400, summaries[0].Subscription.ModelCaps[0].ResetTime)
			_, err = PreConsumeUserSubscription("third", 2, "gpt", 0, 1)
			require.Error(t, err)
			allowed, err := UserActiveSubscriptionsAllowWalletOverflow(2, "gpt")
			require.NoError(t, err)
			assert.True(t, allowed)
			require.NoError(t, AdjustSubscriptionRequest("first", 4)) // Full cap: overage belongs to wallet.
			var user User
			require.NoError(t, db.First(&user, 2).Error)
			assert.Equal(t, 96, user.Quota)
			require.NoError(t, RefundSubscriptionPreConsume("first"))
			require.NoError(t, RefundSubscriptionPreConsume("first"))
			require.NoError(t, db.First(&user, 2).Error)
			assert.Equal(t, 100, user.Quota)
			require.NoError(t, db.First(&sub, 2).Error)
			assert.EqualValues(t, 8, sub.AmountUsed)
			_, err = PreConsumeUserSubscription("request-limit", 2, "gpt", 0, 1)
			require.NoError(t, err)
			_, err = PreConsumeUserSubscription("request-limit-blocked", 2, "gpt", 0, 1)
			require.Error(t, err)
			require.NoError(t, RefundSubscriptionPreConsume("request-limit"))
			// A late refund must not subtract from the new period.
			require.NoError(t, db.Model(&sub).Updates(map[string]any{"last_reset_time": now + 1, "amount_used": 5}).Error)
			require.NoError(t, AdjustSubscriptionRequest("second", 2))
			require.NoError(t, db.First(&user, 2).Error)
			assert.Equal(t, 98, user.Quota)
			require.NoError(t, RefundSubscriptionPreConsume("second"))
			require.NoError(t, db.First(&sub, 2).Error)
			assert.EqualValues(t, 5, sub.AmountUsed)
			// Ten units are available for twenty simultaneous callers.
			require.NoError(t, db.Model(&sub).Updates(map[string]any{"model_caps_json": `[{"cap_key":"limit","models":["*"],"max_quota":10}]`, "amount_total": 10, "amount_used": 0}).Error)
			sqlDB.SetMaxOpenConns(8)
			var successes atomic.Int64
			var wg sync.WaitGroup
			for i := range 20 {
				wg.Go(func() {
					if _, err := PreConsumeUserSubscription(fmt.Sprintf("concurrent-%d", i), 2, "gpt", 0, 1); err == nil {
						successes.Add(1)
					}
				})
			}
			wg.Wait()
			if dialect == "sqlite" {
				assert.Positive(t, successes.Load())
				assert.LessOrEqual(t, successes.Load(), int64(10))
			} else {
				assert.EqualValues(t, 10, successes.Load())
			}
			require.NoError(t, db.First(&sub, 2).Error)
			assert.EqualValues(t, successes.Load(), sub.AmountUsed)
			sqlDB.SetMaxOpenConns(1)
			allowed, err = UserActiveSubscriptionsAllowWalletOverflow(2, "gpt")
			require.NoError(t, err)
			assert.False(t, allowed)
			var count int64
			require.NoError(t, db.Model(&UserSubscriptionModelUsage{}).Where("user_subscription_id = ? AND cap_key = ?", 2, "limit").Count(&count).Error)
			assert.EqualValues(t, 1, count)
			var uniqueUsage UserSubscriptionModelUsage
			require.NoError(t, db.Where("user_subscription_id = ? AND cap_key = ?", 2, "limit").First(&uniqueUsage).Error)
			uniqueUsage.Id = 0
			require.Error(t, db.Create(&uniqueUsage).Error)
			require.NoError(t, db.Model(&sub).Updates(map[string]any{"last_reset_time": now - 86410, "start_time": now - 172800, "next_reset_time": now - 10}).Error)
			resets, err := ResetDueSubscriptions(10)
			require.NoError(t, err)
			assert.Equal(t, 1, resets)
			require.NoError(t, db.First(&sub, 2).Error)
			assert.Zero(t, sub.AmountUsed)
			_, err = PreConsumeUserSubscription("after-reset", 2, "gpt", 0, 2)
			require.NoError(t, err)
			require.Error(t, AdjustSubscriptionRequest("after-reset", 9))
			require.NoError(t, RefundSubscriptionPreConsume("after-reset"))
			// A manual reset that preserves reset times must also reset the cap.
			_, err = PreConsumeUserSubscription("before-manual-reset", 2, "gpt", 0, 2)
			require.NoError(t, err)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return resetUserSubscriptionTx(tx, &sub, &plan, now, false) }))
			_, err = PreConsumeUserSubscription("after-manual-reset", 2, "gpt", 0, 2)
			require.NoError(t, err)
			require.Error(t, AdjustSubscriptionRequest("before-manual-reset", 1))
			require.NoError(t, RefundSubscriptionPreConsume("before-manual-reset"))
			require.NoError(t, db.First(&sub, 2).Error)
			assert.EqualValues(t, 2, sub.AmountUsed)
			// Fresh schema and repeat startup are verified separately from the upgrade.
			for _, table := range tables {
				require.NoError(t, db.Migrator().DropTable(table))
			}
			for range 2 {
				require.NoError(t, db.AutoMigrate(tables...))
			}
		})
	}
}
