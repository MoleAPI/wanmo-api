package controller

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWaitlist(t *testing.T) {
	db := setupManageUserTestDB(t)
	for range 2 {
		require.NoError(t, db.AutoMigrate(&model.WaitlistEntry{}))
	}
	before, turn := common.RegisterEnabled, common.TurnstileCheckEnabled
	defer func() { common.RegisterEnabled, common.TurnstileCheckEnabled = before, turn }()
	common.RegisterEnabled, common.TurnstileCheckEnabled = false, true
	router := gin.New()
	router.POST("/api/waitlist", middleware.WaitlistRateLimit(), middleware.AnonymousRequestBodyLimit(), middleware.TurnstileCheck(), JoinWaitlist)
	router.GET("/api/waitlist/export", middleware.RootAuth(), middleware.NoPAT(), ExportWaitlist)
	submit := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/waitlist", strings.NewReader(body))
		router.ServeHTTP(rec, req)
		return rec
	}
	body := `{"email":" User@example.com ","locale":"zh-CN","source":"start"}`
	require.Contains(t, submit(body).Body.String(), "Turnstile")
	common.TurnstileCheckEnabled = false
	require.Contains(t, submit(`{"email":"bad","locale":"en"}`).Body.String(), "invalid_parameters")
	require.JSONEq(t, `{"success":true}`, submit(body).Body.String())
	require.JSONEq(t, `{"success":true}`, submit(`{"email":"user@example.com","locale":"en"}`).Body.String())
	common.RegisterEnabled = true
	require.Contains(t, submit(body).Body.String(), "registration_open")
	require.Equal(t, http.StatusTooManyRequests, submit(body).Code)
	rows, err := model.WaitlistAfter(0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "start", rows[0].Source)
	require.Equal(t, "user@example.com", rows[0].Email)
	require.Positive(t, rows[0].CreatedAt)
	next, err := model.WaitlistAfter(rows[0].ID)
	require.NoError(t, err)
	require.Empty(t, next)
	for _, role := range []int{0, common.RoleCommonUser, common.RoleAdminUser, common.RoleRootUser} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/waitlist/export", nil)
		if role != 0 {
			u := model.User{Username: "role" + strconv.Itoa(role), Role: role, Status: common.UserStatusEnabled, AffCode: strconv.Itoa(role)}
			require.NoError(t, db.Create(&u).Error)
			auth, err := service.CreateLoginSession(u.Id, "password", "", "")
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+auth.AccessToken)
		}
		router.ServeHTTP(rec, req)
		if role == common.RoleRootUser {
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), rows[0].Email)
		} else {
			require.NotEqual(t, http.StatusOK, rec.Code)
			require.NotContains(t, rec.Body.String(), rows[0].Email)
		}
	}
}
