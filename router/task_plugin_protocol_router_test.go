package router

import (
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestHostProtocolRegistryDrivesProtocolRoutesOnce(t *testing.T) {
	engine := gin.New()
	SetTaskPluginProtocolRouter(engine)

	expected := []string{
		"POST /v1/responses",
		"GET /v1/responses/:response_id",
		"POST /v1/videos",
		"GET /v1/videos/:task_id",
		"GET /v1/videos/:task_id/content",
		"HEAD /v1/videos/:task_id/content",
		"POST /v1/images/generations",
		"POST /v1/images/edits",
	}
	actual := make([]string, 0, len(engine.Routes()))
	for _, route := range engine.Routes() {
		actual = append(actual, fmt.Sprintf("%s %s", route.Method, route.Path))
	}
	sort.Strings(expected)
	sort.Strings(actual)
	assert.Equal(t, expected, actual)
}

func TestResponsesAdmissionCoversRequestForms(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.Create(&model.User{Id: 670004, Username: "wave4-responses", Status: common.UserStatusEnabled, Group: "default"}).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: 670004, Key: "wave4responsestest", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)
	require.NoError(t, setting.UpdateUserRateLimitTiers(`{"free":{"rpm":10,"tpm":1,"concurrency":2},"payg":{"rpm":10,"tpm":1,"concurrency":2},"subscription":{"rpm":10,"tpm":1,"concurrency":2}}`))
	engine := gin.New()
	SetTaskPluginProtocolRouter(engine)
	for _, body := range []string{`{"model":"test","input":"hello"}`, `{"model":"test","input":"hello","stream":true}`, `{"model":"test","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}],"tools":[{"type":"function","name":"weather","parameters":{"type":"object"}}]}`} {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-wave4responsestest")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusTooManyRequests, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "user_tpm_exceeded")
		assert.Equal(t, "1", w.Header().Get("X-RateLimit-Limit-Tokens"))
		assert.Equal(t, "60", w.Header().Get("Retry-After"))
	}
}
