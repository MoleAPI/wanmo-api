package model

import (
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedBonusUser(t *testing.T, percent *float64, quota int) int {
	t.Helper()
	user := User{
		Username:          "topup-bonus-user",
		Password:          "unused-password-hash",
		Role:              common.RoleCommonUser,
		Status:            common.UserStatusEnabled,
		Group:             "default",
		AuthVersion:       1,
		Quota:             quota,
		TopUpBonusPercent: percent,
	}
	require.NoError(t, DB.Create(&user).Error)
	return user.Id
}

func floatPtr(v float64) *float64 { return &v }

func TestApplyTopUpBonus(t *testing.T) {
	for _, tc := range []struct {
		name        string
		percent     *float64
		base        int
		wantQuota   int
		wantPercent float64
	}{
		{name: "no override credits base", percent: nil, base: 1000, wantQuota: 1000, wantPercent: 0},
		{name: "zero credits base", percent: floatPtr(0), base: 1000, wantQuota: 1000, wantPercent: 0},
		{name: "negative credits base", percent: floatPtr(-25), base: 1000, wantQuota: 1000, wantPercent: 0},
		{name: "NaN credits base", percent: floatPtr(math.NaN()), base: 1000, wantQuota: 1000, wantPercent: 0},
		{name: "Inf credits base", percent: floatPtr(math.Inf(1)), base: 1000, wantQuota: 1000, wantPercent: 0},
		// The WG Cards tiers as quoted: pay $10,000 at 25%, receive $12,500.
		{name: "25 percent", percent: floatPtr(25), base: 1000, wantQuota: 1250, wantPercent: 25},
		{name: "50 percent", percent: floatPtr(50), base: 1000, wantQuota: 1500, wantPercent: 50},
		// The cap: at most double, never more.
		{name: "100 percent doubles", percent: floatPtr(100), base: 1000, wantQuota: 2000, wantPercent: 100},
		{name: "over cap clamps to double", percent: floatPtr(1000), base: 1000, wantQuota: 2000, wantPercent: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			require.NoError(t, DB.Exec("DELETE FROM users").Error)
			userId := seedBonusUser(t, tc.percent, 0)

			gotQuota, gotPercent := applyTopUpBonus(DB, userId, tc.base)
			assert.Equal(t, tc.wantQuota, gotQuota)
			assert.Equal(t, tc.wantPercent, gotPercent)
		})
	}
}

// A bonus must never manufacture quota beyond the wallet ceiling. Crediting the
// base is correct here: the customer paid for that much.
func TestApplyTopUpBonusDoesNotOverflowWalletCeiling(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.Exec("DELETE FROM users").Error)
	userId := seedBonusUser(t, floatPtr(100), 0)

	base := common.MaxWalletQuota - 1
	gotQuota, gotPercent := applyTopUpBonus(DB, userId, base)
	assert.Equal(t, base, gotQuota, "an overflowing bonus falls back to the paid amount")
	assert.Zero(t, gotPercent)
}

// A missing user must not fail a settlement for money already received.
func TestApplyTopUpBonusFailsOpenOnLookupError(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.Exec("DELETE FROM users").Error)

	gotQuota, gotPercent := applyTopUpBonus(DB, 999999, 1000)
	assert.Equal(t, 1000, gotQuota)
	assert.Zero(t, gotPercent)
}

// THE GIFT CARD GUARD. Enterprise partners top up with a bonus and then mint
// redemption codes out of that already-bonused balance. If redemption also
// applied the bonus, every card would be worth double and the reseller discount
// would be given away twice.
func TestRedemptionDoesNotApplyTopUpBonus(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.Exec("DELETE FROM users").Error)
	// Migrate explicitly: the table is otherwise only created by whichever
	// redemption test happens to run first, so this passes or fails by ordering.
	require.NoError(t, DB.AutoMigrate(&Redemption{}))
	require.NoError(t, DB.Exec("DELETE FROM redemptions").Error)
	userId := seedBonusUser(t, floatPtr(100), 0)

	redemption := Redemption{
		UserId:      userId,
		Key:         "bonus-guard-key-000000000000000",
		Status:      common.RedemptionCodeStatusEnabled,
		Name:        "gift card",
		Quota:       1000,
		CreatedTime: common.GetTimestamp(),
	}
	require.NoError(t, DB.Create(&redemption).Error)

	credited, err := Redeem(redemption.Key, userId)
	require.NoError(t, err)
	assert.Equal(t, 1000, credited, "a gift card is worth its face value, never the bonus")

	var user User
	require.NoError(t, DB.Where("id = ?", userId).First(&user).Error)
	assert.Equal(t, 1000, user.Quota, "redeeming must not double a 100% bonus user's balance")
}

// Checkout and settlement must judge the same number, or a partner near the
// ceiling passes checkout, pays, and only then has settlement rejected.
func TestValidateTopUpQuotaCapacityAccountsForBonus(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.Exec("DELETE FROM users").Error)

	// Balance leaves room for the base amount but not for the bonused amount.
	base := 1000
	userId := seedBonusUser(t, floatPtr(100), common.MaxWalletQuota-1500)

	err := ValidateTopUpQuotaCapacity(userId, base)
	assert.ErrorIs(t, err, ErrTopUpQuotaLimitExceeded,
		"checkout must reject on the bonused total, not the base")
}

// The bonus lives inside the atomic ceiling check, so it cannot tunnel past it.
func TestCreditTopUpQuotaRespectsCeilingWithBonus(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.Exec("DELETE FROM users").Error)

	startingQuota := common.MaxWalletQuota - 1500
	userId := seedBonusUser(t, floatPtr(100), startingQuota)

	err := DB.Transaction(func(tx *gorm.DB) error {
		bonused, _ := applyTopUpBonus(tx, userId, 1000)
		return creditTopUpQuota(tx, userId, bonused, nil)
	})
	assert.ErrorIs(t, err, ErrTopUpQuotaLimitExceeded)

	var user User
	require.NoError(t, DB.Where("id = ?", userId).First(&user).Error)
	assert.Equal(t, startingQuota, user.Quota, "a rejected credit must leave the balance untouched")
}

func TestPublicTopUpBonusSettlementFallback(t *testing.T) {
	for _, tc := range []struct {
		base int
		rate float64
		want int
	}{
		{5, 0.1, 6}, {10, 0, 10}, {100, 1, 200},
		{100, -1, 100}, {100, 1.01, 100}, {100, math.NaN(), 100},
		{100, math.Inf(1), 100}, {common.MaxWalletQuota, 0.1, common.MaxWalletQuota},
	} {
		assert.Equal(t, tc.want, applyPublicTopUpBonus(tc.base, tc.rate))
	}
}

func TestPaymentPricingSchemaUpgrade(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := useSettlementMatrixDB(t, dialect, &User{}, &TopUp{}, &Log{})
			// Exercise a fresh schema and its second startup before testing an upgrade.
			require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}))
			require.NoError(t, db.Migrator().DropTable(&TopUp{}, &User{}))
			// Recreate wanmo-baseline-2026-11-28 fields, retaining indexes and constraints.
			// The baseline predates checkout binding and credited quota.
			for _, tc := range []struct {
				value any
				added []string
			}{
				{User{}, []string{"EnterpriseVerified"}},
				{TopUp{}, []string{"PublicBonusRate", "NeedInvoice", "InvoiceFeeRate", "CreditedQuota", "PaymentCheckout"}},
			} {
				typ := reflect.TypeOf(tc.value)
				fields := []reflect.StructField{}
				for i := range typ.NumField() {
					field := typ.Field(i)
					if !slices.Contains(tc.added, field.Name) {
						fields = append(fields, field)
					}
				}
				legacy := reflect.New(reflect.StructOf(fields)).Interface()
				stmt := &gorm.Statement{DB: db}
				require.NoError(t, stmt.Parse(tc.value))
				require.NoError(t, db.Table(stmt.Table).Migrator().CreateTable(legacy))
			}
			// Omit new fields when populating a database created by the released version.
			user := User{Username: "upgrade-user", Password: "stored-hash", Quota: 12345, AffCode: "upgrade-aff"}
			require.NoError(t, db.Omit("EnterpriseVerified").Create(&user).Error)
			order := TopUp{UserId: user.Id, Amount: 10, Money: 10.5, TradeNo: "upgrade-trade", Status: common.TopUpStatusSuccess, PaymentProvider: PaymentProviderEpay}
			require.NoError(t, db.Omit("PublicBonusRate", "NeedInvoice", "InvoiceFeeRate", "CreditedQuota", "CheckoutID", "CheckoutCurrency", "CheckoutMode", "CheckoutProductID").Create(&order).Error)
			for range 2 {
				require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}))
				var gotUser User
				require.NoError(t, db.First(&gotUser, user.Id).Error)
				assert.Equal(t, user.Quota, gotUser.Quota)
				assert.Equal(t, user.Password, gotUser.Password)
				assert.False(t, gotUser.EnterpriseVerified)
				got := GetTopUpByTradeNo(order.TradeNo)
				require.NotNil(t, got)
				assert.Equal(t, order.Money, got.Money)
				assert.Equal(t, order.Amount, got.Amount)
				assert.Zero(t, got.PublicBonusRate)
				assert.False(t, got.NeedInvoice)
				assert.Zero(t, got.InvoiceFeeRate)
				assert.True(t, db.Migrator().HasIndex(&TopUp{}, "TradeNo"))
				assert.True(t, db.Migrator().HasIndex(&User{}, "Username"))
			}
			// Verify the added columns remain stable without rechecking legacy column types.
			for _, tc := range []struct {
				value   any
				columns []string
			}{
				{User{}, []string{"Id", "EnterpriseVerified"}},
				{TopUp{}, []string{"Id", "PublicBonusRate", "NeedInvoice", "InvoiceFeeRate"}},
			} {
				fields := []reflect.StructField{}
				typ := reflect.TypeOf(tc.value)
				for _, name := range tc.columns {
					field, ok := typ.FieldByName(name)
					require.True(t, ok)
					fields = append(fields, field)
				}
				projection := reflect.New(reflect.StructOf(fields)).Interface()
				stmt := &gorm.Statement{DB: db}
				require.NoError(t, stmt.Parse(tc.value))
				recorder := &migrationSQLRecorder{}
				require.NoError(t, db.Session(&gorm.Session{Logger: recorder}).Table(stmt.Table).AutoMigrate(projection))
				assert.Empty(t, recorder.schemaMutations())
			}
			duplicate := User{Username: user.Username, Password: "other", AffCode: "other"}
			require.Error(t, db.Create(&duplicate).Error)
			duplicateOrder := TopUp{TradeNo: order.TradeNo}
			require.Error(t, db.Create(&duplicateOrder).Error)
		})
	}
}
