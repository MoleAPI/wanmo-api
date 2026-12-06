package model

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func ParseModelMetadataEnsure(raw []byte) (ModelMetadataOnlyRequest, error) {
	fields, err := common.UnmarshalUniqueObject(raw)
	_, hasDescription := fields["description"]
	wantFields := 4
	if hasDescription {
		wantFields = 6
	}
	if err != nil || len(fields) != wantFields || string(fields["expected_absent"]) != "true" {
		return ModelMetadataOnlyRequest{}, ErrModelMetadataInvalid
	}
	for _, key := range []string{"model_name", "append_tags", "metadata_patch"} {
		if len(fields[key]) == 0 || common.GetJsonType(fields[key]) == "null" {
			return ModelMetadataOnlyRequest{}, ErrModelMetadataInvalid
		}
	}
	request, err := parseModelMetadataDisplay(fields)
	if err != nil {
		return request, err
	}
	if hasDescription {
		expected, err := common.UnmarshalUniqueObject(fields["expected"])
		if err != nil || len(expected) != 1 || common.GetJsonType(expected["description"]) != "string" || common.Unmarshal(fields["expected"], &request.Expected) != nil {
			return request, ErrModelMetadataInvalid
		}
		if *request.Expected.Description != "" {
			return request, ErrModelMetadataConflict
		}
	}
	return request, nil
}

// modelNameCollision also checks the database collation, which may fold accents.
func modelNameCollision(tx *gorm.DB, rows []Model, name string) (bool, error) {
	for _, row := range rows {
		if strings.EqualFold(row.ModelName, name) {
			return true, nil
		}
	}
	var count int64
	err := tx.Model(&Model{}).Where("model_name = ?", name).Count(&count).Error
	return count != 0, err
}

func EnsureModelMetadata(request ModelMetadataOnlyRequest) (ModelMetadataOnlyResult, error) {
	metadataMutationMu.Lock()
	defer metadataMutationMu.Unlock()
	var result ModelMetadataOnlyResult
	err := ReadOptionState(func() error {
		return DB.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Transaction(func(tx *gorm.DB) error {
			if err := lockMetadataMutation(tx); err != nil {
				return err
			}
			var rows []Model
			if err := lockForUpdate(tx).Order("id").Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				if row.NameRule == NameRuleExact && strings.EqualFold(row.ModelName, request.ModelName) {
					return ErrModelMetadataConflict
				}
				if row.NameRule != NameRuleExact && row.MatchesName(request.ModelName) {
					return ErrModelMetadataNotEligible
				}
			}
			if collision, err := modelNameCollision(tx, rows, request.ModelName); err != nil {
				return err
			} else if collision {
				return ErrModelMetadataNotEligible
			}
			if err := lockPublicMetadataModel(tx, request.ModelName); err != nil {
				return err
			}
			var err error
			result, err = applyModelMetadataDisplay(Model{ModelName: request.ModelName}, request)
			if err != nil {
				return err
			}
			now := common.GetTimestamp()
			row := Model{ModelName: request.ModelName, Tags: result.Tags, Metadata: result.Metadata, NameRule: NameRuleExact, Status: 1, SyncOfficial: 1, CreatedTime: now, UpdatedTime: now}
			if result.Description != nil {
				row.Description = *result.Description
			}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			result.ID, result.UpdatedTime, result.Changed = row.Id, row.UpdatedTime, true
			return bumpSyncTopic(tx, SyncTopicModels)
		})
	})
	if err == nil {
		InvalidatePricingCache()
		RefreshPricing()
	}
	return result, err
}

// lockPublicMetadataModel uses exact active abilities, never routing/name fallbacks.
func lockPublicMetadataModel(tx *gorm.DB, name string) error {
	if strings.ContainsAny(name, "*?") || strings.TrimSpace(name) != name || ratio_setting.RoutingMatchModelName(name) != name ||
		strings.HasSuffix(name, "[1m]") || model_setting.IsCatalogHiddenModel(name) {
		return gorm.ErrRecordNotFound
	}
	var abilities []Ability
	if err := tx.Where("model = ?", name).Order("channel_id").Find(&abilities).Error; err != nil {
		return err
	}
	if len(abilities) == 0 {
		return gorm.ErrRecordNotFound
	}
	ids := make([]int, 0, len(abilities))
	for _, ability := range abilities {
		if ability.Model != name {
			return gorm.ErrRecordNotFound
		}
		ids = append(ids, ability.ChannelId)
	}
	// Channel writers acquire the channel row before its abilities.
	var channels []Channel
	if err := lockForUpdate(tx).Select("id", "status").Where("id IN ?", ids).Order("id").Find(&channels).Error; err != nil {
		return err
	}
	if err := lockForUpdate(tx).Where("model = ?", name).Order("channel_id").Find(&abilities).Error; err != nil {
		return err
	}
	enabled := map[int]bool{}
	for _, channel := range channels {
		enabled[channel.Id] = channel.Status == common.ChannelStatusEnabled
	}
	public := setting.GetUserUsableGroupsCopy()
	for _, ability := range abilities {
		if ability.Model != name {
			return gorm.ErrRecordNotFound
		}
		_, usable := public[ability.Group]
		if ability.Enabled && enabled[ability.ChannelId] && len(public) != 0 && (usable || ability.Group == "all") {
			return nil
		}
	}
	return gorm.ErrRecordNotFound
}
