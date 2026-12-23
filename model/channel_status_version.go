package model

import (
	"errors"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
)

// Channel.StatusVersion counts the changes of a channel's status, so that an
// external sync client can write only on top of the status it has seen. Every
// write of the status raises it in the same statement and drops
// status_operation_id from other_info, the name a conditional write gave
// itself. BeforeUpdate refuses a status write that leaves the version out.

const channelStatusOperationKey = "status_operation_id"

var (
	// ErrChannelStatusVersionConflict reports a stored status_version other
	// than the one the caller expected.
	ErrChannelStatusVersionConflict = errors.New("channel status version conflict")
	// ErrChannelStatusWithoutVersion reports a write of channels.status that
	// does not raise status_version.
	ErrChannelStatusWithoutVersion = errors.New("a channel status write must raise status_version")
)

// BeforeCreate starts a new or copied channel without a status history.
func (channel *Channel) BeforeCreate(tx *gorm.DB) error {
	channel.StatusVersion = 0
	channel.setStatusOperation("")
	return nil
}

// BeforeUpdate keeps a new status path from bypassing the version. It sees
// map, column and struct updates; UpdateColumn and raw SQL skip hooks.
func (channel *Channel) BeforeUpdate(tx *gorm.DB) error {
	written, versioned := false, false
	switch dest := tx.Statement.Dest.(type) {
	case map[string]any:
		_, written = dest["status"]
		_, versioned = dest["status_version"]
	case Channel:
		written, versioned = dest.Status != 0, dest.StatusVersion != 0
	case *Channel:
		written, versioned = dest.Status != 0, dest.StatusVersion != 0
	}
	if written && !versioned {
		return ErrChannelStatusWithoutVersion
	}
	return nil
}

// GetStatusOperation is the name the conditional write that set the current
// status gave itself, empty when another path set it.
func (channel *Channel) GetStatusOperation() string {
	operation, _ := channel.GetOtherInfo()[channelStatusOperationKey].(string)
	return operation
}

// setStatusOperation leaves other_info as it is when the name does not change.
func (channel *Channel) setStatusOperation(operation string) {
	info := channel.GetOtherInfo()
	current, stored := info[channelStatusOperationKey]
	if current == operation || (!stored && operation == "") {
		return
	}
	if operation == "" {
		delete(info, channelStatusOperationKey)
	} else {
		info[channelStatusOperationKey] = operation
	}
	channel.SetOtherInfo(info)
}

// isStatusTakeover reports that a request by hand for status would keep the
// stored disable of a conditional write. It counts as a change, so that the
// writer of the disable cannot lift it anymore.
func (channel *Channel) isStatusTakeover(status int) bool {
	return status == common.ChannelStatusManuallyDisabled && channel.Status == status && channel.GetStatusOperation() != ""
}

// addStatusChange puts the changed status of a channel whose row is locked
// into updates. Call it before comparing OtherInfo with the stored one.
func (channel *Channel) addStatusChange(updates map[string]any) {
	channel.setStatusOperation("")
	channel.StatusVersion++
	updates["status"] = channel.Status
	updates["status_version"] = gorm.Expr("status_version + 1")
}

// SetChannelStatusAtVersion sets the status by hand while the stored
// status_version is still expectedVersion, and returns the stored channel. The
// database alone decides: nothing, the cache and the abilities included,
// changes on ErrChannelStatusVersionConflict. A channel already in the status
// keeps its version, reason and operation.
func SetChannelStatusAtVersion(channelID, status int, reason string, expectedVersion int64, operationID string) (stored *Channel, changed bool, err error) {
	// The locks of UpdateChannelStatus, which writes the cache before the row.
	if common.MemoryCacheEnabled {
		channelStatusLock.Lock()
		defer channelStatusLock.Unlock()
	}
	pollingLock := GetChannelPollingLock(channelID)
	pollingLock.Lock()
	defer pollingLock.Unlock()

	var fromStatus int
	changed, err = UpdateChannelOtherInfo(channelID, func(channel *Channel) (map[string]any, error) {
		stored = channel
		if channel.StatusVersion != expectedVersion {
			return nil, ErrChannelStatusVersionConflict
		}
		if channel.Status == status {
			return nil, nil
		}
		fromStatus = channel.Status
		info := channel.GetOtherInfo()
		info["status_reason"] = reason
		info["status_time"] = common.GetTimestamp()
		channel.SetOtherInfo(info)
		channel.setStatusOperation(operationID)
		channel.Status = status
		channel.StatusVersion++
		return map[string]any{"status": status}, nil
	})
	if err != nil {
		return stored, false, err
	}
	if changed {
		CacheUpdateChannelStatus(channelID, status)
		defer BumpSyncTopic(SyncTopicChannels)
		recordChannelDiagnostic(stored, fromStatus, status, reason, channelStatusChange{triggerSource: ChannelStatusTriggerManual})
	}
	// As in UpdateChannelStatus, also repairs abilities that disagree with a
	// status the channel already has.
	if err := UpdateAbilityStatus(channelID, status == common.ChannelStatusEnabled); err != nil {
		common.SysLog(common.LogText("failed to update ability status: channel_id=%d, error=%v", channelID, err))
	}
	return stored, changed, nil
}

// setChannelStatusByTag sets the status of every channel of the tag. Each one
// counts as changed, those already in the status too.
func setChannelStatusByTag(tag string, status int) error {
	const reason = "manual tag operation"
	type transition struct {
		channel *Channel
		from    int
	}
	var recorded []transition
	err := DB.Transaction(func(tx *gorm.DB) error {
		recorded = nil
		var channels []*Channel
		if err := lockForUpdate(tx).Omit("key_enc").Where("tag = ?", tag).Order("id").Find(&channels).Error; err != nil {
			return err
		}
		for _, channel := range channels {
			from, otherInfo := channel.Status, channel.OtherInfo
			channel.Status = status
			// An explicit tag disable also cancels the automatic restoration of a
			// channel that was disabled because all its keys were unavailable.
			info := channel.GetOtherInfo()
			if status == common.ChannelStatusManuallyDisabled && channel.ChannelInfo.IsMultiKey && info["status_reason"] == ChannelStatusReasonAllKeysDisabled {
				info["status_reason"] = reason
				info["status_time"] = common.GetTimestamp()
				channel.SetOtherInfo(info)
				if from != status {
					recorded = append(recorded, transition{channel, from})
				}
			}
			updates := map[string]any{}
			channel.addStatusChange(updates)
			if channel.OtherInfo != otherInfo {
				updates["other_info"] = channel.OtherInfo
			}
			if err := tx.Model(&Channel{}).Where("id = ?", channel.Id).Updates(updates).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, change := range recorded {
		recordChannelDiagnostic(change.channel, change.from, status, reason, channelStatusChange{})
	}
	defer BumpSyncTopic(SyncTopicChannels)
	return UpdateAbilityStatusByTag(tag, status == common.ChannelStatusEnabled)
}
