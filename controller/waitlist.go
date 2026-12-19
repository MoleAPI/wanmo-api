package controller

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

func JoinWaitlist(c *gin.Context) {
	common.OptionMapRWMutex.RLock()
	open := common.RegisterEnabled
	common.OptionMapRWMutex.RUnlock()
	if open {
		common.ApiErrorStatus(c, http.StatusOK, common.NewMessage("Registration is open"), gin.H{"error": gin.H{"code": "registration_open"}})
		return
	}
	var req struct {
		Email  string `json:"email" validate:"required,max=254,email"`
		Locale string `json:"locale" validate:"required,max=35,bcp47_language_tag"`
		Source string `json:"source" validate:"max=128"`
	}
	err := common.DecodeJsonBody(c.Request.Body, &req)
	req.Email = model.NormalizeEmail(req.Email)
	req.Locale = strings.TrimSpace(req.Locale)
	req.Source = strings.TrimSpace(req.Source)
	if err != nil || strings.ContainsAny(req.Source, "\x00\r\n") || common.Validate.Struct(req) != nil {
		common.ApiErrorStatus(c, http.StatusOK, common.NewMessage("Invalid parameters"), gin.H{"error": gin.H{"code": "invalid_parameters"}})
		return
	}
	entry := model.WaitlistEntry{Email: req.Email, Locale: req.Locale, Source: req.Source}
	if err := entry.Insert(); err != nil {
		common.ApiErrorStatus(c, http.StatusOK, common.NewMessage("Failed to join waitlist"), gin.H{"error": gin.H{"code": "waitlist_failed"}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

func ExportWaitlist(c *gin.Context) {
	after, err := strconv.Atoi(c.DefaultQuery("after", "0"))
	if err != nil || after < 0 {
		common.ApiErrorMsg(c, "Invalid parameters")
		return
	}
	entries, err := model.WaitlistAfter(after)
	if err != nil {
		common.ApiErrorMsg(c, "Failed to export waitlist")
		return
	}
	common.ApiSuccess(c, entries)
}
