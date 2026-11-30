package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseContactPayloadCompatibility(t *testing.T) {
	previousEmail := common.ContactEmail
	common.OptionMapRWMutex.Lock()
	previousOptions := common.OptionMap
	// Refuse delivery locally so this contract check cannot send real mail.
	common.OptionMap = map[string]string{"EmailProvider": "test-disabled"}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.ContactEmail = previousEmail
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previousOptions
		common.OptionMapRWMutex.Unlock()
	})
	router := gin.New()
	router.POST("/api/contact", fuegoWithBody(SendContactMessage))
	for _, tc := range []struct {
		email, body, message string
	}{
		{"", `{"email":"buyer@example.com","message":"Enterprise inquiry"}`, "Contact form is not available"},
		{"operator@example.com", `{"name":"Buyer","email":"buyer@example.com","subject":"Enterprise plan","message":"Please contact us about an enterprise plan.","company":"Example Inc"}`, "Failed to send message, please try again later"},
		{"operator@example.com", `{"email":"invalid","message":"Enterprise inquiry"}`, "Invalid parameters"},
		{"operator@example.com", `{"email":"buyer@example.com","message":"short"}`, "Invalid parameters"},
		{"operator@example.com", `{"email":"buyer@example.com","message":"` + strings.Repeat("x", 5001) + `"}`, "Invalid parameters"},
	} {
		common.ContactEmail = tc.email
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/contact", strings.NewReader(tc.body)))
		require.Equal(t, http.StatusOK, response.Code)
		var envelope struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &envelope))
		assert.False(t, envelope.Success)
		assert.Equal(t, tc.message, envelope.Message)
	}
}
