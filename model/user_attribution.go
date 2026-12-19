package model

import (
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"gorm.io/gorm/clause"
)

const directAttributionLabel = "(direct)"

var attributionClickIDTypes = map[string]struct{}{
	"gclid": {}, "fbclid": {}, "rdt_cid": {}, "ttclid": {},
	"msclkid": {}, "twclid": {}, "li_fat_id": {},
}

// UserAttribution stores the immutable registration cohort touch points.
type UserAttribution struct {
	ID           int    `json:"id" gorm:"primaryKey"`
	UserID       int    `json:"user_id" gorm:"uniqueIndex;not null"`
	SignupMethod string `json:"signup_method" gorm:"type:varchar(32)"`
	AffCode      string `json:"aff_code" gorm:"type:varchar(32)"`
	InviterID    int    `json:"inviter_id" gorm:"index"`

	FirstUTMSource    string `json:"first_utm_source" gorm:"type:varchar(64);index"`
	FirstUTMMedium    string `json:"first_utm_medium" gorm:"type:varchar(64)"`
	FirstUTMCampaign  string `json:"first_utm_campaign" gorm:"type:varchar(128);index"`
	FirstUTMContent   string `json:"first_utm_content" gorm:"type:varchar(128)"`
	FirstUTMTerm      string `json:"first_utm_term" gorm:"type:varchar(128)"`
	FirstClickIDType  string `json:"first_click_id_type" gorm:"type:varchar(16)"`
	FirstClickID      string `json:"first_click_id" gorm:"type:varchar(128);index"`
	FirstLandingPath  string `json:"first_landing_path" gorm:"type:varchar(256)"`
	FirstReferrerHost string `json:"first_referrer_host" gorm:"type:varchar(128)"`
	FirstSeenAt       int64  `json:"first_seen_at" gorm:"bigint"`

	LastUTMSource    string `json:"last_utm_source" gorm:"type:varchar(64);index"`
	LastUTMMedium    string `json:"last_utm_medium" gorm:"type:varchar(64)"`
	LastUTMCampaign  string `json:"last_utm_campaign" gorm:"type:varchar(128);index"`
	LastUTMContent   string `json:"last_utm_content" gorm:"type:varchar(128)"`
	LastUTMTerm      string `json:"last_utm_term" gorm:"type:varchar(128)"`
	LastClickIDType  string `json:"last_click_id_type" gorm:"type:varchar(16)"`
	LastClickID      string `json:"last_click_id" gorm:"type:varchar(128)"`
	LastLandingPath  string `json:"last_landing_path" gorm:"type:varchar(256)"`
	LastReferrerHost string `json:"last_referrer_host" gorm:"type:varchar(128)"`
	LastSeenAt       int64  `json:"last_seen_at" gorm:"bigint"`

	CreatedAt int64 `json:"created_at" gorm:"bigint;index"`
}

func cleanAttributionString(value string, limit int, lower bool) string {
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == unicode.ReplacementChar || r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, value))
	if lower {
		value = strings.ToLower(value)
	}
	if len(value) > limit {
		value = value[:limit]
	}
	return value
}

func cleanAttributionTouch(touch *dto.AttributionTouch) dto.AttributionTouch {
	if touch == nil {
		return dto.AttributionTouch{}
	}
	clean := dto.AttributionTouch{
		UTMSource:    cleanAttributionString(touch.UTMSource, 64, true),
		UTMMedium:    cleanAttributionString(touch.UTMMedium, 64, true),
		UTMCampaign:  cleanAttributionString(touch.UTMCampaign, 128, false),
		UTMContent:   cleanAttributionString(touch.UTMContent, 128, false),
		UTMTerm:      cleanAttributionString(touch.UTMTerm, 128, false),
		ClickIDType:  cleanAttributionString(touch.ClickIDType, 16, true),
		ClickID:      cleanAttributionString(touch.ClickID, 128, false),
		LandingPath:  cleanAttributionString(touch.LandingPath, 256, false),
		ReferrerHost: cleanAttributionString(touch.ReferrerHost, 128, true),
		SeenAt:       touch.SeenAt,
	}
	if _, ok := attributionClickIDTypes[clean.ClickIDType]; !ok {
		clean.ClickIDType = ""
	}
	if index := strings.IndexAny(clean.LandingPath, "?#"); index >= 0 {
		clean.LandingPath = clean.LandingPath[:index]
	}
	if clean.LandingPath != "" && !strings.HasPrefix(clean.LandingPath, "/") {
		clean.LandingPath = ""
	}
	return clean
}

func attributionTouchFields(prefix string, touch dto.AttributionTouch) map[string]any {
	return map[string]any{
		prefix + "utm_source": touch.UTMSource, prefix + "utm_medium": touch.UTMMedium,
		prefix + "utm_campaign": touch.UTMCampaign, prefix + "utm_content": touch.UTMContent,
		prefix + "utm_term": touch.UTMTerm, prefix + "click_id_type": touch.ClickIDType,
		prefix + "click_id": touch.ClickID, prefix + "landing_path": touch.LandingPath,
		prefix + "referrer_host": touch.ReferrerHost, prefix + "seen_at": touch.SeenAt,
	}
}

// RecordUserAttribution is idempotent and never overwrites the first row.
func RecordUserAttribution(userID int, signupMethod, affCode string, inviterID int, payload *dto.AttributionPayload) error {
	if userID <= 0 {
		return nil
	}
	var first, last dto.AttributionTouch
	if payload != nil {
		first = cleanAttributionTouch(payload.First)
		if payload.Last != nil {
			last = cleanAttributionTouch(payload.Last)
		} else {
			last = first
		}
	}
	values := map[string]any{
		"user_id": userID, "signup_method": cleanAttributionString(signupMethod, 32, false),
		"aff_code": cleanAttributionString(affCode, 32, false), "inviter_id": inviterID,
		"created_at": time.Now().Unix(),
	}
	for key, value := range attributionTouchFields("first_", first) {
		values[key] = value
	}
	for key, value := range attributionTouchFields("last_", last) {
		values[key] = value
	}
	return DB.Model(&UserAttribution{}).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "user_id"}}, DoNothing: true}).Create(values).Error
}

type AttributionSummaryQuery struct {
	StartTime int64
	EndTime   int64
	Touch     string
	GroupBy   string
	Limit     int
}

type AttributionSummaryRow struct {
	Key            string  `json:"key"`
	Signups        int64   `json:"signups"`
	PayingUsers    int64   `json:"paying_users"`
	ConversionRate float64 `json:"conversion_rate"`
	RevenueCents   int64   `json:"revenue_cents"`
	ARPUCents      int64   `json:"arpu_cents"`
}

func attributionGroupValue(item UserAttribution, touch, groupBy string) string {
	prefix := "First"
	if touch == "last" {
		prefix = "Last"
	}
	values := map[string]string{
		"source":        itemValue(item, prefix+"UTMSource"),
		"campaign":      itemValue(item, prefix+"UTMCampaign"),
		"medium":        itemValue(item, prefix+"UTMMedium"),
		"landing_path":  itemValue(item, prefix+"LandingPath"),
		"referrer_host": itemValue(item, prefix+"ReferrerHost"),
	}
	key := values[groupBy]
	if key == "" {
		return directAttributionLabel
	}
	return key
}

func itemValue(item UserAttribution, field string) string {
	switch field {
	case "FirstUTMSource":
		return item.FirstUTMSource
	case "FirstUTMCampaign":
		return item.FirstUTMCampaign
	case "FirstUTMMedium":
		return item.FirstUTMMedium
	case "FirstLandingPath":
		return item.FirstLandingPath
	case "FirstReferrerHost":
		return item.FirstReferrerHost
	case "LastUTMSource":
		return item.LastUTMSource
	case "LastUTMCampaign":
		return item.LastUTMCampaign
	case "LastUTMMedium":
		return item.LastUTMMedium
	case "LastLandingPath":
		return item.LastLandingPath
	case "LastReferrerHost":
		return item.LastReferrerHost
	default:
		return ""
	}
}

func GetAttributionSummary(query AttributionSummaryQuery) ([]AttributionSummaryRow, error) {
	if query.StartTime <= 0 {
		query.StartTime = time.Now().Add(-30 * 24 * time.Hour).Unix()
	}
	if query.EndTime <= 0 {
		query.EndTime = time.Now().Unix()
	}
	if query.Touch != "last" {
		query.Touch = "first"
	}
	if query.GroupBy == "" {
		query.GroupBy = "source"
	}
	if query.Limit <= 0 || query.Limit > 200 {
		query.Limit = 50
	}
	var items []UserAttribution
	if err := DB.Where("created_at >= ? AND created_at <= ?", query.StartTime, query.EndTime).Find(&items).Error; err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return []AttributionSummaryRow{}, nil
	}
	userIDs := make([]int, 0, len(items))
	seen := map[int]bool{}
	for _, item := range items {
		if !seen[item.UserID] {
			seen[item.UserID] = true
			userIDs = append(userIDs, item.UserID)
		}
	}
	var topups []struct {
		UserID     int
		Money      float64
		PaidAmount float64
	}
	if err := DB.Model(&TopUp{}).Select("user_id, money, paid_amount").Where("user_id IN ? AND status = ?", userIDs, common.TopUpStatusSuccess).Find(&topups).Error; err != nil {
		return nil, err
	}
	var orders []struct {
		UserID int
		Money  float64
	}
	if err := DB.Model(&SubscriptionOrder{}).Select("user_id, money").Where("user_id IN ? AND status = ?", userIDs, common.TopUpStatusSuccess).Find(&orders).Error; err != nil {
		return nil, err
	}
	money := map[int]int64{}
	paid := map[int]bool{}
	for _, row := range topups {
		amount := row.PaidAmount
		if amount <= 0 {
			amount = row.Money
		}
		money[row.UserID] += int64(math.Round(amount * 100))
		if amount > 0 {
			paid[row.UserID] = true
		}
	}
	for _, row := range orders {
		money[row.UserID] += int64(math.Round(row.Money * 100))
		if row.Money > 0 {
			paid[row.UserID] = true
		}
	}
	groups := map[string]*AttributionSummaryRow{}
	for _, item := range items {
		key := attributionGroupValue(item, query.Touch, query.GroupBy)
		row := groups[key]
		if row == nil {
			row = &AttributionSummaryRow{Key: key}
			groups[key] = row
		}
		row.Signups++
		if paid[item.UserID] {
			row.PayingUsers++
		}
		row.RevenueCents += money[item.UserID]
	}
	result := make([]AttributionSummaryRow, 0, len(groups))
	for _, row := range groups {
		row.ConversionRate = float64(row.PayingUsers) / float64(row.Signups)
		row.ARPUCents = row.RevenueCents / row.Signups
		result = append(result, *row)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].RevenueCents != result[j].RevenueCents {
			return result[i].RevenueCents > result[j].RevenueCents
		}
		return result[i].Key < result[j].Key
	})
	if len(result) > query.Limit {
		result = result[:query.Limit]
	}
	return result, nil
}
