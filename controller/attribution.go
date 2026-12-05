package controller

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

var attributionGroupByValues = map[string]struct{}{
	"source": {}, "campaign": {}, "medium": {}, "landing_path": {}, "referrer_host": {},
}

// GetAttributionSummary returns registration-cohort revenue grouped by a
// first- or last-touch acquisition field. It is intentionally admin-only.
func GetAttributionSummary(c *gin.Context) {
	query := model.AttributionSummaryQuery{
		Touch:   strings.ToLower(strings.TrimSpace(c.DefaultQuery("touch", "first"))),
		GroupBy: strings.ToLower(strings.TrimSpace(c.DefaultQuery("group_by", "source"))),
		Limit:   50,
	}
	if query.Touch != "first" && query.Touch != "last" {
		common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("invalid touch"))
		return
	}
	if _, ok := attributionGroupByValues[query.GroupBy]; !ok {
		common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("invalid group_by"))
		return
	}
	if value := strings.TrimSpace(c.Query("start_time")); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed < 0 {
			common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("invalid start_time"))
			return
		}
		query.StartTime = parsed
	}
	if value := strings.TrimSpace(c.Query("end_time")); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed < 0 {
			common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("invalid end_time"))
			return
		}
		query.EndTime = parsed
	}
	if value := strings.TrimSpace(c.Query("limit")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 || parsed > 200 {
			common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("invalid limit"))
			return
		}
		query.Limit = parsed
	}
	rows, err := model.GetAttributionSummary(query)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"items": rows})
}
