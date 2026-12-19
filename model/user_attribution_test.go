package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func useAttributionTestDB(t *testing.T, models ...any) *gorm.DB {
	t.Helper()
	previous := DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(models...))
	DB = db
	t.Cleanup(func() { DB = previous })
	return db
}

func TestRecordUserAttributionSanitizesAndDoesNotOverwrite(t *testing.T) {
	db := useAttributionTestDB(t, &UserAttribution{})
	payload := &dto.AttributionPayload{First: &dto.AttributionTouch{
		UTMSource: " Reddit\x00", ClickIDType: "bad", LandingPath: "/pricing?token=secret#x", SeenAt: 10,
	}}
	require.NoError(t, RecordUserAttribution(7, "password", " aff ", 3, payload))
	require.NoError(t, RecordUserAttribution(7, "oauth:github", "other", 9, nil))
	var row UserAttribution
	require.NoError(t, db.First(&row, "user_id = ?", 7).Error)
	assert.Equal(t, "reddit", row.FirstUTMSource)
	assert.Empty(t, row.FirstClickIDType)
	assert.Equal(t, "/pricing", row.FirstLandingPath)
	assert.Equal(t, "/pricing", row.LastLandingPath)
	assert.Equal(t, "aff", row.AffCode)
	assert.Equal(t, 3, row.InviterID)
}

func TestAttributionSummaryUsesSuccessfulRevenueOnly(t *testing.T) {
	db := useAttributionTestDB(t, &UserAttribution{}, &TopUp{}, &SubscriptionOrder{})
	require.NoError(t, RecordUserAttribution(10, "password", "", 0, &dto.AttributionPayload{First: &dto.AttributionTouch{UTMSource: "reddit"}}))
	require.NoError(t, RecordUserAttribution(11, "password", "", 0, &dto.AttributionPayload{First: &dto.AttributionTouch{UTMSource: "reddit"}}))
	require.NoError(t, db.Create(&TopUp{UserId: 10, TradeNo: "paid", Money: 12.34, PaidAmount: 12.34, Status: common.TopUpStatusSuccess}).Error)
	require.NoError(t, db.Create(&TopUp{UserId: 11, TradeNo: "refunded", Money: 8, Status: common.TopUpStatusRefunded}).Error)
	rows, err := GetAttributionSummary(AttributionSummaryQuery{StartTime: 1, EndTime: 9999999999, GroupBy: "source", Limit: 50})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "reddit", rows[0].Key)
	assert.Equal(t, int64(2), rows[0].Signups)
	assert.Equal(t, int64(1), rows[0].PayingUsers)
	assert.Equal(t, int64(1234), rows[0].RevenueCents)
	assert.Equal(t, int64(617), rows[0].ARPUCents)
}

func TestAttributionSummaryLabelsEmptySourceAsDirect(t *testing.T) {
	useAttributionTestDB(t, &UserAttribution{}, &TopUp{}, &SubscriptionOrder{})
	require.NoError(t, RecordUserAttribution(12, "password", "", 0, nil))
	rows, err := GetAttributionSummary(AttributionSummaryQuery{StartTime: 1, EndTime: 9999999999, GroupBy: "source"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, directAttributionLabel, rows[0].Key)
	assert.Equal(t, int64(1), rows[0].Signups)
}

func TestSubscriptionPlanTierKeyPersists(t *testing.T) {
	db := useAttributionTestDB(t, &SubscriptionPlan{})
	plan := &SubscriptionPlan{Title: "Pro", TierKey: "pro"}
	require.NoError(t, db.Create(plan).Error)
	var stored SubscriptionPlan
	require.NoError(t, db.First(&stored, plan.Id).Error)
	assert.Equal(t, "pro", stored.TierKey)
}
