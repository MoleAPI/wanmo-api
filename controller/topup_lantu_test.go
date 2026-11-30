package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type lanTuTestTransport func(*http.Request) (*http.Response, error)

func (transport lanTuTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestLanTuCheckoutAndSettlement(t *testing.T) {
	testPaymentDatabaseMatrix(t, runLanTuCheckoutAndSettlement)
}

func testPaymentDatabaseMatrix(t *testing.T, test func(*testing.T)) {
	t.Helper()
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			oldDB, oldLogDB := model.DB, model.LOG_DB
			oldDialect, oldRedis := common.MainDatabaseType(), common.RedisEnabled
			t.Cleanup(func() {
				model.DB, model.LOG_DB = oldDB, oldLogDB
				common.SetMainDatabaseType(oldDialect)
				common.RedisEnabled = oldRedis
			})
			if dialect == "sqlite" {
				openTokenControllerTestDB(t)
			} else {
				dsn := os.Getenv("TEST_" + strings.ToUpper(dialect) + "_DSN")
				if dsn == "" {
					t.Skip("disposable database DSN is unset")
				}
				db, _ := openTokenControllerExternalDB(t, dialect, dsn)
				model.DB, model.LOG_DB = db, db
				require.False(t, db.Migrator().HasTable(&model.TopUp{}), "the test needs an empty database")
				require.False(t, db.Migrator().HasTable(&model.User{}), "the test needs an empty database")
				require.False(t, db.Migrator().HasTable(&model.Log{}), "the test needs an empty database")
				require.False(t, db.Migrator().HasTable(&model.SubscriptionOrder{}), "the test needs an empty database")
				t.Cleanup(func() {
					assert.NoError(t, db.Migrator().DropTable(&model.TopUp{}, &model.User{}, &model.Log{}, &model.SubscriptionOrder{}))
				})
			}
			require.NoError(t, model.DB.AutoMigrate(&model.TopUp{}, &model.User{}, &model.Log{}, &model.SubscriptionOrder{}))
			test(t)
		})
	}
}

func runLanTuCheckoutAndSettlement(t *testing.T) {
	t.Helper()
	confirmPaymentComplianceForTest(t)
	oldMerchant, oldKey, oldEnabled := setting.LantuMchID, setting.LantuSecretKey, setting.LantuEnabled
	oldCallback, oldServer := operation_setting.CustomCallbackAddress, system_setting.ServerAddress
	oldHTTPClient := lanTuHTTPClient
	t.Cleanup(func() {
		setting.LantuMchID, setting.LantuSecretKey, setting.LantuEnabled = oldMerchant, oldKey, oldEnabled
		operation_setting.CustomCallbackAddress, system_setting.ServerAddress = oldCallback, oldServer
		lanTuHTTPClient = oldHTTPClient
	})
	setting.LantuMchID, setting.LantuSecretKey = "test-merchant", "test-signing-key"
	operation_setting.CustomCallbackAddress = "https://gateway.example"
	system_setting.ServerAddress = "https://gateway.example"
	user := model.User{Username: "lantu-customer", Group: "default"}
	require.NoError(t, model.DB.Create(&user).Error)
	other := model.User{Username: "another-customer", Group: "default", AffCode: "other"}
	require.NoError(t, model.DB.Create(&other).Error)

	var tradeNo, charge string
	queryTotal := ""
	queryCalls := 0
	lanTuHTTPClient = &http.Client{Transport: lanTuTestTransport(func(req *http.Request) (*http.Response, error) {
		require.NoError(t, req.ParseForm())
		values := map[string]string{
			"mch_id": req.PostForm.Get("mch_id"), "timestamp": req.PostForm.Get("timestamp"),
			"out_trade_no": req.PostForm.Get("out_trade_no"),
		}
		var response string
		switch req.URL.Path {
		case lanTuNativePath, lanTuJumpH5Path:
			tradeNo, charge = values["out_trade_no"], req.PostForm.Get("total_fee")
			values["body"], values["total_fee"] = req.PostForm.Get("body"), charge
			values["notify_url"] = req.PostForm.Get("notify_url")
			assert.Equal(t, "https://gateway.example/api/user/lantu/notify", values["notify_url"])
			if req.URL.Path == lanTuNativePath {
				response = `{"code":0,"data":{"code_url":"weixin://wxpay/example"}}`
			} else {
				assert.NotEmpty(t, req.PostForm.Get("return_url"))
				response = `{"code":0,"data":"https://checkout.example/pay"}`
			}
		case lanTuQueryPath:
			queryCalls++
			response = fmt.Sprintf(`{"code":0,"data":{"mch_id":"test-merchant","out_trade_no":%q,"pay_no":"payment","total_fee":%q,"pay_status":1}}`,
				values["out_trade_no"], queryTotal)
		default:
			t.Fatalf("unexpected Lantu API path %q", req.URL.Path)
		}
		assert.Equal(t, "test-merchant", values["mch_id"])
		assert.True(t, common.VerifyLanTuSignature(values, req.PostForm.Get("sign"), setting.LantuSecretKey))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}

	invoke := func(method, path, body, contentType string, id int, handler gin.HandlerFunc) string {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(method, path, strings.NewReader(body))
		c.Request.Header.Set("Content-Type", contentType)
		c.Set("id", id)
		c.Set("group", "default")
		handler(c)
		return recorder.Body.String()
	}
	checkout := func(client string) string {
		return invoke(http.MethodPost, "/lantu/pay", fmt.Sprintf(`{"amount":2,"client":%q}`, client), "application/json", user.Id, RequestLanTuPay)
	}
	setting.LantuEnabled = false
	require.Contains(t, checkout("native"), `"success":false`)
	require.Empty(t, tradeNo)
	setting.LantuEnabled = true
	require.Contains(t, checkout("native"), `"pay_link_kind":"qr_text"`)
	require.NotEmpty(t, tradeNo)
	require.Contains(t, invoke(http.MethodGet, "/status?trade_no="+tradeNo, "", "", other.Id, GetLanTuOrderStatus), `"success":false`)
	require.Zero(t, queryCalls)

	notify := func(total string, validSignature bool) string {
		signed := map[string]string{
			"code": "0", "timestamp": "123", "mch_id": "test-merchant", "order_no": "order",
			"out_trade_no": tradeNo, "pay_no": "payment", "total_fee": total,
		}
		form := url.Values{}
		for name, value := range signed {
			form.Set(name, value)
		}
		if validSignature {
			form.Set("sign", common.GenerateLanTuSignature(signed, setting.LantuSecretKey))
		}
		return invoke(http.MethodPost, "/notify", form.Encode(), "application/x-www-form-urlencoded", 0, LanTuPayNotify)
	}
	assert.Equal(t, "FAIL", notify(charge, false))
	assert.Equal(t, "FAIL", notify("0.01", true))
	assert.Zero(t, queryCalls)
	queryTotal = "0.01"
	assert.Equal(t, "FAIL", notify(charge, true))
	assert.Equal(t, common.TopUpStatusPending, model.GetTopUpByTradeNo(tradeNo).Status)
	forgetLanTuQuery(tradeNo)
	queryTotal = charge
	assert.Equal(t, "SUCCESS", notify(charge, true))
	assert.Equal(t, "SUCCESS", notify(charge, true))
	assert.Equal(t, 2, queryCalls)
	paid := model.GetTopUpByTradeNo(tradeNo)
	require.Equal(t, common.TopUpStatusSuccess, paid.Status)
	assert.Equal(t, "payment", paid.ProviderPaymentId)
	assert.Equal(t, paid.Money, paid.PaidAmount)
	require.NoError(t, model.DB.First(&user, user.Id).Error)
	assert.Equal(t, int(2*common.QuotaPerUnit), user.Quota)

	require.Contains(t, checkout("h5"), `"pay_link_kind":"url"`)
	queryTotal = charge
	require.Contains(t, invoke(http.MethodGet, "/status?trade_no="+tradeNo, "", "", user.Id, GetLanTuOrderStatus), `"status":"success"`)
	require.NoError(t, model.DB.First(&user, user.Id).Error)
	assert.Equal(t, int(4*common.QuotaPerUnit), user.Quota)
}
