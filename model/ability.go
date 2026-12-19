package model

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/notify"
	"github.com/QuantumNous/new-api/pkg/channelprobe"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Ability struct {
	Group     string  `json:"group" gorm:"type:varchar(64);primaryKey;autoIncrement:false"`
	Model     string  `json:"model" gorm:"type:varchar(255);primaryKey;autoIncrement:false"`
	ChannelId int     `json:"channel_id" gorm:"primaryKey;autoIncrement:false;index"`
	Enabled   bool    `json:"enabled"`
	Priority  *int64  `json:"priority" gorm:"bigint;default:0;index"`
	Weight    uint    `json:"weight" gorm:"default:0;index"`
	Tag       *string `json:"tag" gorm:"index"`
}

type AbilityWithChannel struct {
	Ability
	ChannelType    int     `json:"channel_type"`
	ChannelStatus  int     `json:"-"`
	ChannelSetting *string `json:"-"`
}

func GetAllEnableAbilityWithChannels() ([]AbilityWithChannel, error) {
	var abilities []AbilityWithChannel
	err := DB.Table("abilities").
		Select("abilities.*, channels.type as channel_type, channels.status as channel_status, channels.setting as channel_setting").
		Joins("left join channels on abilities.channel_id = channels.id").
		Where("abilities.enabled = ?", true).
		Scan(&abilities).Error
	return abilities, err
}

// GetAllAbilityWithChannels returns every ability row (enabled and disabled) so
// pricing can surface offline models (those with all channels auto-disabled).
func GetAllAbilityWithChannels() ([]AbilityWithChannel, error) {
	var abilities []AbilityWithChannel
	err := DB.Table("abilities").
		Select("abilities.*, channels.type as channel_type, channels.status as channel_status, channels.setting as channel_setting").
		Joins("left join channels on abilities.channel_id = channels.id").
		Scan(&abilities).Error
	return abilities, err
}

// GroupsWithEnabledChannel returns every group that currently has at least one
// enabled channel behind it.
//
// UserUsableGroups is an options map and knows nothing about channel health, so
// the key dialog offered groups whose channels were all auto-disabled. Pinning
// to one of those fails every request with the pinned-group 503 until a channel
// recovers, which is exactly the lockout the pin error was written for.
func GroupsWithEnabledChannel() (map[string]bool, error) {
	var groups []string
	err := DB.Table("abilities").
		Where("enabled = ?", true).
		Distinct(commonGroupCol).
		Pluck(commonGroupCol, &groups).Error
	if err != nil {
		return nil, err
	}
	live := make(map[string]bool, len(groups))
	for _, g := range groups {
		live[g] = true
	}
	return live, nil
}

// GroupsServingModel returns every group with at least one enabled channel
// serving this model. It backs the token price band, which selects lanes by
// ratio rather than by name.
//
// The abilities primary key is (group, model, channel_id), so filtering on
// model alone cannot use it and this is a sequential scan. Callers must keep it
// off the unbanded request path and reuse one result per request.
func GroupsServingModel(model string) ([]string, error) {
	var groups []string
	err := DB.Table("abilities").
		Where("model = ? and enabled = ?", model, true).
		Distinct(commonGroupCol).
		Pluck(commonGroupCol, &groups).Error
	if err != nil {
		return nil, err
	}
	return groups, nil
}

// GroupsListingModel is GroupsServingModel without the enabled filter: the
// groups a model would route through once any of its channels is back.
func GroupsListingModel(model string) ([]string, error) {
	var groups []string
	err := DB.Table("abilities").
		Where("model = ?", model).
		Distinct(commonGroupCol).
		Pluck(commonGroupCol, &groups).Error
	return groups, err
}

func GetGroupEnabledModels(group string) []string {
	var models []string
	// Find distinct models
	DB.Table("abilities").Where(commonGroupCol+" = ? and enabled = ?", group, true).Distinct("model").Pluck("model", &models)
	return models
}

// GetGroupsEnabledModels answers for the whole group list in one query per
// chunk. The per-group form ran one query per group, and a token without an
// explicit auto list resolves to every usable Auto group (3.8k): /v1/models
// took 21s and SillyTavern gave up on it. Chunked so the IN list stays under
// every dialect's parameter cap; sorted so the listing is stable.
func GetGroupsEnabledModels(groups []string) []string {
	seen := make(map[string]struct{})
	models := make([]string, 0)
	const chunk = 500
	for start := 0; start < len(groups); start += chunk {
		end := min(start+chunk, len(groups))
		var part []string
		DB.Table("abilities").Where(commonGroupCol+" IN ? and enabled = ?", groups[start:end], true).Distinct("model").Pluck("model", &part)
		for _, m := range part {
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			models = append(models, m)
		}
	}
	sort.Strings(models)
	return models
}

func GetEnabledModels() []string {
	var models []string
	// Find distinct models
	DB.Table("abilities").Where("enabled = ?", true).Distinct("model").Pluck("model", &models)
	return models
}

// HasEnabledChannelForModelOutsideGroups reports whether any enabled channel
// serves the model through a group NOT in excludeGroups. Used to tell a
// pinned-token user whether their override (rather than the whole platform)
// is what locked them out.
func HasEnabledChannelForModelOutsideGroups(model string, excludeGroups []string) bool {
	if DB == nil {
		return false
	}
	var count int64
	query := DB.Table("abilities").Where("model = ? and enabled = ?", model, true)
	if len(excludeGroups) > 0 {
		query = query.Where(commonGroupCol+" NOT IN ?", excludeGroups)
	}
	query.Count(&count)
	return count > 0
}

func GetAllEnableAbilities() []Ability {
	var abilities []Ability
	DB.Find(&abilities, "enabled = ?", true)
	return abilities
}

func getPriority(group string, model string, retry int) (int, error) {

	var priorities []int
	err := DB.Model(&Ability{}).
		Select("DISTINCT(priority)").
		Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true).
		Order("priority DESC").              // 按优先级降序排序
		Pluck("priority", &priorities).Error // Pluck用于将查询的结果直接扫描到一个切片中

	if err != nil {
		// 处理错误
		return 0, err
	}

	if len(priorities) == 0 {
		// 如果没有查询到优先级，则返回错误
		return 0, errors.New("database consistency has been broken")
	}

	// 确定要使用的优先级
	var priorityToUse int
	if retry >= len(priorities) {
		// 如果重试次数大于优先级数，则使用最小的优先级
		priorityToUse = priorities[len(priorities)-1]
	} else {
		priorityToUse = priorities[retry]
	}
	return priorityToUse, nil
}

func getChannelQuery(group string, model string, retry int) (*gorm.DB, error) {
	maxPrioritySubQuery := DB.Model(&Ability{}).Select("MAX(priority)").Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true)
	channelQuery := DB.Where(commonGroupCol+" = ? and model = ? and enabled = ? and priority = (?)", group, model, true, maxPrioritySubQuery)
	if retry != 0 {
		priority, err := getPriority(group, model, retry)
		if err != nil {
			return nil, err
		} else {
			channelQuery = DB.Where(commonGroupCol+" = ? and model = ? and enabled = ? and priority = ?", group, model, true, priority)
		}
	}

	return channelQuery, nil
}

func GetChannel(
	group string,
	model string,
	retry int,
	filters []dto.ChannelFilter,
	skipIDs ...map[int]bool,
) (*Channel, error) {
	ch, _, _, err := GetChannelWithReason(group, model, retry, filters, skipIDs...)
	return ch, err
}

func GetChannelWithReason(
	group string,
	model string,
	retry int,
	filters []dto.ChannelFilter,
	skipIDs ...map[int]bool,
) (*Channel, dto.ChannelFilterKind, bool, error) {
	var abilities []Ability
	err := DB.Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true).Order("priority DESC, weight DESC").Find(&abilities).Error
	if err != nil {
		return nil, "", false, err
	}
	abilities, emptiedBy := filterAbilitiesByConstraintsWithReason(abilities, model, filters)
	// Like the memory cache, retry with the routing name (for example without
	// @ modifiers) when no channel serves the exact name.
	if normalized := ratio_setting.RoutingMatchModelName(model); len(abilities) == 0 && normalized != "" && normalized != model {
		var normAbilities []Ability
		err = DB.Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, normalized, true).Order("priority DESC, weight DESC").Find(&normAbilities).Error
		if err != nil {
			return nil, "", false, err
		}
		var normEmptied dto.ChannelFilterKind
		abilities, normEmptied = filterAbilitiesByConstraintsWithReason(normAbilities, model, filters)
		if len(abilities) == 0 && emptiedBy == "" {
			emptiedBy = normEmptied
		}
	}
	if len(abilities) == 0 {
		return nil, emptiedBy, false, nil
	}
	priorities := make([]int64, 0)
	seen := make(map[int64]bool)
	for _, ability := range abilities {
		priority := int64(0)
		if ability.Priority != nil {
			priority = *ability.Priority
		}
		if !seen[priority] {
			seen[priority] = true
			priorities = append(priorities, priority)
		}
	}
	sort.Slice(priorities, func(i, j int) bool { return priorities[i] > priorities[j] })
	if retry >= len(priorities) {
		retry = len(priorities) - 1
	}
	targetPriority := priorities[retry]
	abilities = lo.Filter(abilities, func(ability Ability, _ int) bool {
		return ability.Priority == nil && targetPriority == 0 || ability.Priority != nil && *ability.Priority == targetPriority
	})
	if len(skipIDs) > 0 && len(skipIDs[0]) > 0 {
		filtered := make([]Ability, 0, len(abilities))
		for _, ability_ := range abilities {
			if !skipIDs[0][ability_.ChannelId] {
				filtered = append(filtered, ability_)
			}
		}
		abilities = filtered
	}
	channel := Channel{}
	if len(abilities) > 0 {
		// Randomly choose one
		weightSum := uint(0)
		for _, ability_ := range abilities {
			weightSum += ability_.Weight + 10
		}
		// Randomly choose one
		weight := common.GetRandomInt(int(weightSum))
		for _, ability_ := range abilities {
			weight -= int(ability_.Weight) + 10
			//log.Printf("weight: %d, ability weight: %d", weight, *ability_.Weight)
			if weight <= 0 {
				channel.Id = ability_.ChannelId
				break
			}
		}
	} else {
		return nil, "", true, nil
	}
	err = DB.First(&channel, "id = ?", channel.Id).Error
	return &channel, "", true, err
}

// filterAbilitiesByConstraints applies the same ChannelSatisfiesFilters
// predicate used by the memory-cache path. A failed channel lookup fails
// closed when a task-plugin identity, own-purpose objection, or client profile
// filter is required and fails open otherwise.
func filterAbilitiesByConstraints(abilities []Ability, modelName string, filters []dto.ChannelFilter) []Ability {
	kept, _ := filterAbilitiesByConstraintsWithReason(abilities, modelName, filters)
	return kept
}

func filterAbilitiesByConstraintsWithReason(abilities []Ability, modelName string, filters []dto.ChannelFilter) ([]Ability, dto.ChannelFilterKind) {
	if len(abilities) == 0 {
		return nil, ""
	}

	channelIds := make([]int, 0, len(abilities))
	seen := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		if _, ok := seen[ability.ChannelId]; ok {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIds = append(channelIds, ability.ChannelId)
	}

	var channels []*Channel
	if err := DB.Where("id IN ?", channelIds).Find(&channels).Error; err != nil {
		if identityFilterRequiresKey(filters) || slices.ContainsFunc(filters, func(f dto.ChannelFilter) bool {
			return f.Kind == dto.FilterOwnPurposeObjection || f.Kind == dto.FilterClientProfile
		}) {
			return nil, ""
		}
		return abilities, ""
	}

	channelsByID := make(map[int]*Channel, len(channels))
	for _, channel := range channels {
		channelsByID[channel.Id] = channel
	}

	kept := abilities
	for _, kind := range filterEvalOrder {
		kindFilters := filtersByKind(filters, kind)
		if len(kindFilters) == 0 {
			continue
		}
		next := make([]Ability, 0, len(kept))
		for _, ability := range kept {
			channel, exists := channelsByID[ability.ChannelId]
			if candidatePassesKindFilters(channel, exists, modelName, kind, kindFilters) {
				next = append(next, ability)
			}
		}
		if len(kept) > 0 && len(next) == 0 {
			return next, kind
		}
		kept = next
	}
	return kept, ""
}

func identityFilterRequiresKey(filters []dto.ChannelFilter) bool {
	for _, filter := range filters {
		if filter.Kind == dto.FilterTaskPluginIdentity && filter.TaskPluginKey != "" {
			return true
		}
	}
	return false
}

func (channel *Channel) AddAbilities(tx *gorm.DB) error {
	models_ := strings.Split(channel.Models, ",")
	groups_ := strings.Split(channel.Group, ",")
	probeState := channelprobe.StateFromOtherInfo(channel.OtherInfo)
	abilitySet := make(map[string]struct{})
	abilities := make([]Ability, 0, len(models_))
	for _, model := range models_ {
		for _, group := range groups_ {
			key := group + "|" + model
			if _, exists := abilitySet[key]; exists {
				continue
			}
			abilitySet[key] = struct{}{}
			ability := Ability{
				Group:     group,
				Model:     model,
				ChannelId: channel.Id,
				Enabled:   channel.Status == common.ChannelStatusEnabled && !probeState.IsBlocked(model),
				Priority:  channel.Priority,
				Weight:    uint(channel.GetWeight()),
				Tag:       channel.Tag,
			}
			abilities = append(abilities, ability)
		}
	}
	if len(abilities) == 0 {
		return nil
	}
	// choose DB or provided tx
	useDB := DB
	if tx != nil {
		useDB = tx
	}
	for _, chunk := range lo.Chunk(abilities, 50) {
		err := useDB.Clauses(clause.OnConflict{DoNothing: true}).Create(&chunk).Error
		if err != nil {
			return err
		}
	}
	return nil
}

func (channel *Channel) DeleteAbilities() error {
	return DB.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error
}

// UpdateAbilities updates abilities of this channel.
// Make sure the channel is completed before calling this function.
func (channel *Channel) UpdateAbilities(tx *gorm.DB) error {
	isNewTx := false
	// 如果没有传入事务，创建新的事务
	if tx == nil {
		tx = DB.Begin()
		if tx.Error != nil {
			return tx.Error
		}
		isNewTx = true
		defer func() {
			if r := recover(); r != nil {
				tx.Rollback()
			}
		}()
	}
	// The stored probe state decides which models stay routed: the channel
	// passed in may come from an edit form that carries no other_info.
	var stored Channel
	if err := tx.Select("other_info").First(&stored, channel.Id).Error; err != nil {
		if isNewTx {
			tx.Rollback()
		}
		return err
	}
	probeState := channelprobe.StateFromOtherInfo(stored.OtherInfo)

	// First delete all abilities of this channel
	err := tx.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error
	if err != nil {
		if isNewTx {
			tx.Rollback()
		}
		return err
	}

	// Then add new abilities
	models_ := channel.GetModels()
	groups_ := strings.Split(channel.Group, ",")
	abilitySet := make(map[string]struct{})
	abilities := make([]Ability, 0, len(models_))
	for _, model := range models_ {
		for _, group := range groups_ {
			key := group + "|" + model
			if _, exists := abilitySet[key]; exists {
				continue
			}
			abilitySet[key] = struct{}{}
			ability := Ability{
				Group:     group,
				Model:     model,
				ChannelId: channel.Id,
				Enabled:   channel.Status == common.ChannelStatusEnabled && !probeState.IsBlocked(model),
				Priority:  channel.Priority,
				Weight:    uint(channel.GetWeight()),
				Tag:       channel.Tag,
			}
			abilities = append(abilities, ability)
		}
	}

	if len(abilities) > 0 {
		for _, chunk := range lo.Chunk(abilities, 50) {
			err = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&chunk).Error
			if err != nil {
				if isNewTx {
					tx.Rollback()
				}
				return err
			}
		}
	}

	// 如果是新创建的事务，需要提交
	if isNewTx {
		return tx.Commit().Error
	}

	return nil
}

// UpdateAbilityStatus disables every ability of the channel, or enables the
// abilities of the models its probe state does not block.
func UpdateAbilityStatus(channelId int, status bool) error {
	var err error
	if status {
		var channel Channel
		err = DB.Select("id", "status", "other_info").First(&channel, channelId).Error
		if err == nil {
			err = DB.Transaction(func(tx *gorm.DB) error {
				return syncChannelAbilityStatus(tx, &channel, channelprobe.StateFromOtherInfo(channel.OtherInfo))
			})
		}
	} else {
		err = DB.Model(&Ability{}).Where("channel_id = ?", channelId).Select("enabled").Update("enabled", false).Error
	}
	if err == nil {
		notify.MarkDirty("ability_status")
	}
	return err
}

// UpdateAbilityStatusByTag is UpdateAbilityStatus for every channel of a tag.
func UpdateAbilityStatusByTag(tag string, status bool) error {
	var err error
	if status {
		var channels []*Channel
		err = DB.Select("id", "status", "other_info").Where("tag = ?", tag).Find(&channels).Error
		if err == nil {
			err = DB.Transaction(func(tx *gorm.DB) error {
				for _, channel := range channels {
					if err := syncChannelAbilityStatus(tx, channel, channelprobe.StateFromOtherInfo(channel.OtherInfo)); err != nil {
						return err
					}
				}
				return nil
			})
		}
	} else {
		err = DB.Model(&Ability{}).Where("tag = ?", tag).Select("enabled").Update("enabled", false).Error
	}
	if err == nil {
		notify.MarkDirty("ability_status_tag")
	}
	return err
}

// syncChannelAbilityStatus sets each ability of the channel to whether it may
// route: the channel is enabled and its probe state does not block the model.
// Run it inside a transaction; it writes the enabled models before the
// blocked ones.
func syncChannelAbilityStatus(tx *gorm.DB, channel *Channel, state channelprobe.State) error {
	abilities := tx.Model(&Ability{}).Where("channel_id = ?", channel.Id).Select("enabled")
	if channel.Status != common.ChannelStatusEnabled {
		return abilities.Update("enabled", false).Error
	}
	if err := abilities.Update("enabled", true).Error; err != nil {
		return err
	}
	blocked := make([]string, 0)
	for modelName := range state.Models {
		if state.IsBlocked(modelName) {
			blocked = append(blocked, modelName)
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	return tx.Model(&Ability{}).Where("channel_id = ? AND model IN ?", channel.Id, blocked).
		Select("enabled").Update("enabled", false).Error
}

func UpdateAbilityByTag(tag string, newTag *string, priority *int64, weight *uint) error {
	ability := Ability{}
	if newTag != nil {
		ability.Tag = newTag
	}
	if priority != nil {
		ability.Priority = priority
	}
	if weight != nil {
		ability.Weight = *weight
	}
	return DB.Model(&Ability{}).Where("tag = ?", tag).Updates(ability).Error
}

var fixLock = sync.Mutex{}

func FixAbility() (int, int, error) {
	lock := fixLock.TryLock()
	if !lock {
		return 0, 0, errors.New("a repair task is already running, please try again later")
	}
	defer fixLock.Unlock()

	// Rebuild per-channel WITHOUT a leading global truncate. With memory cache off,
	// routing reads the abilities table live per request, so `TRUNCATE TABLE abilities`
	// leaves EVERY model unroutable until the chunked rebuild refills it (seconds) -
	// live requests fail and channels auto-disable en masse (the "mass up/down after
	// every sync" incident; sync calls this via /api/channel/fix on every run). Each
	// channel's rows are instead swapped inside a per-chunk transaction, so the table
	// is never globally empty; a final orphan sweep removes rows for deleted channels
	// (the only thing the truncate did that the per-channel delete does not).
	var channels []*Channel
	err := DB.Model(&Channel{}).Find(&channels).Error
	if err != nil {
		return 0, 0, err
	}
	if len(channels) == 0 {
		return 0, 0, nil
	}
	successCount := 0
	failCount := 0
	for _, chunk := range lo.Chunk(channels, 50) {
		ids := lo.Map(chunk, func(c *Channel, _ int) int { return c.Id })
		txErr := DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("channel_id IN ?", ids).Delete(&Ability{}).Error; err != nil {
				return err
			}
			for _, channel := range chunk {
				if err := channel.AddAbilities(tx); err != nil {
					return err
				}
			}
			return nil
		})
		if txErr != nil {
			common.SysLog(fmt.Sprintf("Rebuild abilities chunk failed: %s", txErr.Error()))
			failCount += len(chunk)
			continue
		}
		successCount += len(chunk)
	}
	// Sweep abilities whose channel no longer exists (the truncate's orphan role,
	// now scoped so it never touches a live channel's rows).
	if err := DB.Where("channel_id NOT IN (?)", DB.Model(&Channel{}).Select("id")).
		Delete(&Ability{}).Error; err != nil {
		common.SysLog(fmt.Sprintf("Orphan ability sweep failed: %s", err.Error()))
	}
	InitChannelCache()
	BumpSyncTopic(SyncTopicChannels)
	return successCount, failCount, nil
}

// DeleteOrphanedAbilities removes ability rows whose channel_id no longer exists
// in the channels table. Orphans accumulate when a channel is removed via a path
// that skips the cascade (raw SQL, older code, partial ops); left in place they
// make /v1/models advertise + route to dead channels, causing model_not_found.
// Safe to run any time: it only deletes routes that can never resolve.
func DeleteOrphanedAbilities() (int64, error) {
	result := DB.Where("channel_id NOT IN (?)",
		DB.Model(&Channel{}).Select("id"),
	).Delete(&Ability{})
	if result.Error != nil {
		return 0, result.Error
	}
	if result.RowsAffected > 0 {
		InitChannelCache()
	}
	return result.RowsAffected, nil
}
