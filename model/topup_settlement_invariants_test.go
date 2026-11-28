package model

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// Every gateway that settles a paid order must hold the same three invariants:
// take a real row lock, convert money through the shared strict helper, and push
// the credit into the user quota cache. These are asserted against the source
// rather than through a database, because each one was broken by a merge that
// compiled and passed every behavioural test: two gateways arrived using the
// GORM v1 lock form that GORM v2 silently ignores, multiplying a float64 into
// the UPDATE instead of converting, and never syncing the cache.
func TestRechargeFunctionsShareSettlementInvariants(t *testing.T) {
	src, err := os.ReadFile("topup.go")
	require.NoError(t, err)

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "topup.go", src, 0)
	require.NoError(t, err)

	settlers := map[string]bool{
		"rechargeAmountTopUp":  true, // shared by Epay and Lantu
		"Recharge":             true,
		"ManualCompleteTopUp":  true,
		"RechargeCreem":        true,
		"RechargeWaffo":        true,
		"RechargeWaffoPancake": true,
		"RechargeNowPayments":  true,
		"RechargeDeloPay":      true,
	}

	bodies := map[string]string{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || !settlers[fn.Name.Name] {
			continue
		}
		bodies[fn.Name.Name] = string(src[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset])
	}

	require.Len(t, bodies, len(settlers), "a settlement function was renamed or removed")

	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			assert.NotContains(t, body, `Set("gorm:query_option"`,
				"GORM v2 ignores the v1 locking form, so this settles without a row lock and a retried webhook can credit twice")
			assert.Contains(t, body, "lockForUpdate(tx)",
				"settlement must lock the order row so concurrent deliveries serialise")
			assert.Contains(t, body, "QuotaFromDecimalStrict",
				"money must convert through the shared helper, which rejects non-positive and out-of-range quota")
			assert.Contains(t, body, "syncCreditUserQuotaCache",
				"a credit that skips the cache leaves Redis under-reporting the balance the user paid for")
			assert.Contains(t, body, "applyTopUpBonus",
				"a settler that skips the bonus silently underpays enterprise partners on money already received")
		})
	}
}

func useSettlementMatrixDB(t *testing.T, dialect common.DatabaseType, tables ...any) *gorm.DB {
	t.Helper()
	var driver gorm.Dialector
	versionQuery := "SELECT version()"
	switch dialect {
	case common.DatabaseTypeSQLite:
		driver = sqlite.Open(":memory:")
		versionQuery = "SELECT sqlite_version()"
	case common.DatabaseTypeMySQL:
		dsn := os.Getenv("TEST_MYSQL_DSN")
		if dsn == "" {
			t.Skip("TEST_MYSQL_DSN is not configured")
		}
		driver = mysql.Open(dsn)
	case common.DatabaseTypePostgreSQL:
		dsn := os.Getenv("TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_DSN is not configured")
		}
		driver = postgres.Open(dsn)
	}
	db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{
		TablePrefix: fmt.Sprintf("w1_%d_", time.Now().UnixNano()),
	}})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	mainDB, logDB := DB, LOG_DB
	mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
	redisEnabled := common.RedisEnabled
	DB, LOG_DB = db, db
	common.SetMainDatabaseType(dialect)
	common.SetLogDatabaseType(dialect)
	common.RedisEnabled = false
	t.Cleanup(func() {
		DB, LOG_DB = mainDB, logDB
		common.SetMainDatabaseType(mainType)
		common.SetLogDatabaseType(logType)
		common.RedisEnabled = redisEnabled
		assert.NoError(t, db.Migrator().DropTable(tables...))
		assert.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(tables...))
	var version string
	require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
	t.Logf("%s %s", dialect, version)
	return db
}

func TestTopUpSettlementNegativeBalanceAndBalanceCap(t *testing.T) {
	const credit = 10
	oldQuotaPerUnit := common.QuotaPerUnit
	common.QuotaPerUnit = credit / 2
	t.Cleanup(func() { common.QuotaPerUnit = oldQuotaPerUnit })

	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := useSettlementMatrixDB(t, dialect, &User{}, &TopUp{}, &Log{})
			for i, tt := range []struct {
				name  string
				start int
				want  int
				err   error
			}{
				{"NegativeBalance", -3, 7, nil},
				{"NegativeBalanceStillOwes", -30, -20, nil},
				{"NegativeBalanceMinInt", math.MinInt, math.MinInt + credit, nil},
				{"BalanceCapExact", common.MaxWalletQuota - credit, common.MaxWalletQuota, nil},
				{"BalanceCapOverflow", common.MaxWalletQuota - credit + 1, common.MaxWalletQuota - credit + 1, ErrTopUpQuotaLimitExceeded},
			} {
				t.Run(tt.name, func(t *testing.T) {
					user := User{Username: tt.name, AffCode: fmt.Sprint(i), Status: common.UserStatusEnabled, Quota: tt.start}
					require.NoError(t, db.Create(&user).Error)
					order := createEpayTestOrder(t, user.Id, fmt.Sprintf("w1-topup-%d", i), PaymentProviderEpay, common.TopUpStatusPending)

					alreadyDone, err := RechargeEpay(order.TradeNo, "alipay", "")
					assert.False(t, alreadyDone)
					reloaded := GetTopUpByTradeNo(order.TradeNo)
					require.NotNil(t, reloaded)
					if tt.err != nil {
						require.ErrorIs(t, err, tt.err)
						assert.Equal(t, common.TopUpStatusPending, reloaded.Status)
						assert.Zero(t, reloaded.CreditedQuota)
					} else {
						require.NoError(t, err)
						assert.Equal(t, common.TopUpStatusSuccess, reloaded.Status)
						assert.EqualValues(t, credit, reloaded.CreditedQuota)
						alreadyDone, err = RechargeEpay(order.TradeNo, "alipay", "")
						require.NoError(t, err)
						assert.True(t, alreadyDone)
					}
					assert.Equal(t, tt.want, getUserQuotaForPaymentGuardTest(t, user.Id))
				})
			}
		})
	}
}
