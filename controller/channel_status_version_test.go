package controller

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const versionTestReason = "manual:before"

// newVersionedChannel stores a channel at status_version 5 whose last status
// change was a conditional write named op-before. A channel that brings the key
// status_operation_id is stored without one, as after a change by hand.
func newVersionedChannel(t *testing.T, channel model.Channel) *model.Channel {
	t.Helper()
	channel.Name, channel.Type, channel.Models, channel.Group = t.Name(), max(channel.Type, 1), "version-model", "default"
	if channel.Key == "" {
		channel.Key = "key-one"
	}
	info := channel.GetOtherInfo()
	if info["status_reason"] == nil {
		info["status_reason"] = versionTestReason
	}
	info["source"] = "kept"
	if _, ok := info["status_operation_id"]; !ok {
		info["status_operation_id"] = "op-before"
	} else {
		delete(info, "status_operation_id")
	}
	channel.SetOtherInfo(info)
	require.NoError(t, channel.Insert())
	t.Cleanup(func() { require.NoError(t, channel.Delete()) })
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", channel.Id).
		Updates(map[string]any{"status_version": 5, "other_info": common.MapToJsonStr(info)}).Error)
	model.InitChannelCache()
	return storedVersionedChannel(t, channel.Id)
}

func storedVersionedChannel(t *testing.T, id int) *model.Channel {
	t.Helper()
	stored, err := model.GetChannelById(id, true)
	require.NoError(t, err)
	return stored
}

func enabledAbilityCount(t *testing.T, id int) (count int64) {
	t.Helper()
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ? AND enabled = ?", id, true).Count(&count).Error)
	return count
}

func postChannelStatus(t *testing.T, engine *gin.Engine, id int, body map[string]any) (int, map[string]any) {
	t.Helper()
	encoded, err := common.Marshal(body)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/api/channel/"+strconv.Itoa(id)+"/status", bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	var response map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	return recorder.Code, response
}

// A request that names the status_version it saw switches the channel only
// while the database still holds that version, whatever this node has cached.
func TestSetChannelStatusAtExpectedVersion(t *testing.T) {
	database, engine, admin := setupIMSIntegrationTest(t, nil)
	require.NoError(t, database.Model(admin).Update("role", common.RoleRootUser).Error)
	admin.Role = common.RoleRootUser
	const enabled, disabled = common.ChannelStatusEnabled, common.ChannelStatusManuallyDisabled
	for _, cacheEnabled := range []bool{false, true} {
		t.Run("cache="+strconv.FormatBool(cacheEnabled), func(t *testing.T) {
			common.MemoryCacheEnabled = cacheEnabled

			t.Run("writes once and names the operation", func(t *testing.T) {
				channel := newVersionedChannel(t, model.Channel{Status: enabled})
				body := map[string]any{"status": disabled, "expected_version": 5, "operation_id": "op-1"}
				code, response := postChannelStatus(t, engine, channel.Id, body)
				assert.Equal(t, http.StatusOK, code)
				assert.Equal(t, true, response["success"], response)
				assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(disabled), "status_version": float64(6), "operation_id": "op-1", "changed": true}, response["data"])
				stored := storedVersionedChannel(t, channel.Id)
				info := stored.GetOtherInfo()
				assert.Equal(t, disabled, stored.Status)
				assert.Equal(t, "op-1", info["status_operation_id"])
				assert.Equal(t, "manual:"+admin.Username, info["status_reason"])
				assert.Equal(t, "kept", info["source"])
				assert.Zero(t, enabledAbilityCount(t, channel.Id))
				if cacheEnabled {
					cached, err := model.CacheGetChannel(channel.Id)
					require.NoError(t, err)
					assert.Equal(t, disabled, cached.Status)
				}

				// The same request again, as after a timeout, changes nothing.
				code, response = postChannelStatus(t, engine, channel.Id, body)
				assert.Equal(t, http.StatusConflict, code)
				assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(disabled), "status_version": float64(6)}, response["data"])
				assert.Equal(t, stored, storedVersionedChannel(t, channel.Id))

				// Reusing the operation name for the next write keeps it.
				_, response = postChannelStatus(t, engine, channel.Id, map[string]any{"status": enabled, "expected_version": 6, "operation_id": "op-1"})
				assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(enabled), "status_version": float64(7), "operation_id": "op-1", "changed": true}, response["data"])
				assert.Equal(t, int64(1), enabledAbilityCount(t, channel.Id))
			})

			t.Run("refuses a stale version", func(t *testing.T) {
				channel := newVersionedChannel(t, model.Channel{Status: enabled})
				for _, expected := range []int64{0, 4, 6} {
					code, response := postChannelStatus(t, engine, channel.Id, map[string]any{"status": disabled, "expected_version": expected, "operation_id": "op-stale"})
					assert.Equal(t, http.StatusConflict, code)
					assert.Equal(t, false, response["success"])
					assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(enabled), "status_version": float64(5)}, response["data"])
				}
				assert.Equal(t, channel, storedVersionedChannel(t, channel.Id))
				assert.Equal(t, int64(1), enabledAbilityCount(t, channel.Id))
				if cacheEnabled {
					cached, err := model.CacheGetChannel(channel.Id)
					require.NoError(t, err)
					assert.Equal(t, enabled, cached.Status)
					assert.True(t, model.IsChannelEnabledForGroupModel("default", "version-model", channel.Id))
				}
			})

			t.Run("already in the target status", func(t *testing.T) {
				channel := newVersionedChannel(t, model.Channel{Status: disabled})
				code, response := postChannelStatus(t, engine, channel.Id, map[string]any{"status": disabled, "expected_version": 5, "operation_id": "op-2"})
				assert.Equal(t, http.StatusOK, code)
				assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(disabled), "status_version": float64(5), "operation_id": "op-before", "changed": false}, response["data"])
				assert.Equal(t, channel, storedVersionedChannel(t, channel.Id))
			})

			t.Run("a version without an operation clears the last one", func(t *testing.T) {
				channel := newVersionedChannel(t, model.Channel{Status: enabled})
				_, response := postChannelStatus(t, engine, channel.Id, map[string]any{"status": disabled, "expected_version": 5})
				assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(disabled), "status_version": float64(6), "operation_id": "", "changed": true}, response["data"])
				assert.NotContains(t, storedVersionedChannel(t, channel.Id).GetOtherInfo(), "status_operation_id")
			})
		})
	}

	t.Run("a disable by hand takes over from the sync client", func(t *testing.T) {
		for name, disable := range map[string]func(id int){
			"status route": func(id int) { postChannelStatus(t, engine, id, map[string]any{"status": disabled}) },
			"edit": func(id int) {
				response := serveIMSRequest(t, engine, http.MethodPut, "/api/channel/", map[string]any{"id": id, "status": disabled})
				require.Equal(t, true, response["success"], response)
			},
		} {
			for _, cacheEnabled := range []bool{false, true} {
				common.MemoryCacheEnabled = cacheEnabled
				channel := newVersionedChannel(t, model.Channel{Status: enabled})
				code, _ := postChannelStatus(t, engine, channel.Id, map[string]any{"status": disabled, "expected_version": 5, "operation_id": "op-sync"})
				require.Equal(t, http.StatusOK, code)

				disable(channel.Id)

				code, response := postChannelStatus(t, engine, channel.Id, map[string]any{"status": enabled, "expected_version": 6, "operation_id": "op-reopen"})
				assert.Equal(t, http.StatusConflict, code, name)
				assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(disabled), "status_version": float64(7)}, response["data"], name)
				assert.Equal(t, disabled, storedVersionedChannel(t, channel.Id).Status, name)
				assert.Zero(t, enabledAbilityCount(t, channel.Id), name)
			}
		}
	})

	t.Run("the database decides, not a stale cache", func(t *testing.T) {
		common.MemoryCacheEnabled = true
		channel := newVersionedChannel(t, model.Channel{Status: enabled})
		// Another node disables the channel; this node still caches it enabled.
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", channel.Id).
			Updates(map[string]any{"status": disabled, "status_version": 6}).Error)
		code, _ := postChannelStatus(t, engine, channel.Id, map[string]any{"status": disabled, "expected_version": 5})
		assert.Equal(t, http.StatusConflict, code)
		code, response := postChannelStatus(t, engine, channel.Id, map[string]any{"status": enabled, "expected_version": 6})
		assert.Equal(t, http.StatusOK, code)
		assert.Equal(t, true, response["data"].(map[string]any)["changed"], response)
		assert.Equal(t, enabled, storedVersionedChannel(t, channel.Id).Status)
	})

	t.Run("one of two concurrent requests wins", func(t *testing.T) {
		common.MemoryCacheEnabled = false
		channel := newVersionedChannel(t, model.Channel{Status: enabled})
		var codes [2]int
		var requests sync.WaitGroup
		for i := range codes {
			requests.Go(func() {
				codes[i], _ = postChannelStatus(t, engine, channel.Id, map[string]any{"status": disabled, "expected_version": 5, "operation_id": "op-" + strconv.Itoa(i)})
			})
		}
		requests.Wait()
		assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, codes[:])
		stored := storedVersionedChannel(t, channel.Id)
		assert.Equal(t, int64(6), stored.StatusVersion)
		assert.Equal(t, "op-"+strconv.Itoa(slices.Index(codes[:], http.StatusOK)), stored.GetOtherInfo()["status_operation_id"])
	})

	// This process serializes its own writers, so another node is played by a
	// write between the read and the write of the request under test. It keeps
	// other_info, so only the version can tell the two apart.
	t.Run("another node writes between the read and the write", func(t *testing.T) {
		common.MemoryCacheEnabled = false
		channel := newVersionedChannel(t, model.Channel{Status: enabled})
		var done atomic.Bool
		require.NoError(t, database.Callback().Query().After("gorm:query").Register("test:other_node", func(tx *gorm.DB) {
			if tx.Statement.Table != "channels" || !done.CompareAndSwap(false, true) {
				return
			}
			assert.NoError(t, database.Model(&model.Channel{}).Where("id = ?", channel.Id).
				Updates(map[string]any{"status": common.ChannelStatusAutoDisabled, "status_version": 6}).Error)
		}))
		defer func() { _ = database.Callback().Query().Remove("test:other_node") }()

		stored, changed, err := model.SetChannelStatusAtVersion(channel.Id, disabled, "manual:late", 5, "op-late")

		require.ErrorIs(t, err, model.ErrChannelStatusVersionConflict)
		assert.False(t, changed)
		assert.Equal(t, int64(6), stored.StatusVersion)
		after := storedVersionedChannel(t, channel.Id)
		assert.Equal(t, common.ChannelStatusAutoDisabled, after.Status)
		assert.Equal(t, int64(6), after.StatusVersion)
		assert.Equal(t, channel.OtherInfo, after.OtherInfo)
		assert.Equal(t, int64(1), enabledAbilityCount(t, channel.Id), "a refused request leaves the abilities alone")
	})

	t.Run("invalid parameters", func(t *testing.T) {
		common.MemoryCacheEnabled = false
		channel := newVersionedChannel(t, model.Channel{Status: enabled})
		for name, fields := range map[string]map[string]any{
			"operation without a version": {"operation_id": "op"},
			"operation too long":          {"expected_version": 5, "operation_id": strings.Repeat("x", 65)},
			"negative version":            {"expected_version": -1},
		} {
			fields["status"] = disabled
			_, response := postChannelStatus(t, engine, channel.Id, fields)
			assert.Equal(t, false, response["success"], name)
			assert.Equal(t, "Invalid parameters", response["message"], name)
		}
		assert.Equal(t, channel, storedVersionedChannel(t, channel.Id))
		_, response := postChannelStatus(t, engine, channel.Id, map[string]any{"status": disabled, "expected_version": 5, "operation_id": strings.Repeat("é", 64)})
		assert.Equal(t, true, response["success"], response)
	})
}

// Every path that changes a channel's status raises its version by one and
// drops the name of the last conditional write; one that leaves the status
// alone keeps both. A new path belongs in this table: Channel.BeforeUpdate
// refuses a status write that leaves the version out.
func TestEveryChannelStatusPathRaisesTheVersion(t *testing.T) {
	_, engine, admin := setupIMSIntegrationTest(t, nil)
	engine.POST("/api/channel/tag/disabled", fuegoWithBody(DisableTagChannels))
	engine.POST("/api/channel/tag/enabled", fuegoWithBody(EnableTagChannels))
	engine.POST("/api/channel/multi_key/manage", fuegoWithBody(ManageMultiKeys))
	require.NoError(t, model.DB.Model(admin).Update("role", common.RoleRootUser).Error)
	admin.Role = common.RoleRootUser

	const enabled, manual, auto = common.ChannelStatusEnabled, common.ChannelStatusManuallyDisabled, common.ChannelStatusAutoDisabled
	const exhausted = model.ChannelStatusReasonAllKeysDisabled
	post := func(path string, body map[string]any) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			if path == "/api/channel/multi_key/manage" {
				body["channel_id"] = channel.Id
			}
			response := serveIMSRequest(t, engine, http.MethodPost, path, body)
			require.Equal(t, true, response["success"], response)
		}
	}
	status := func(status int) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			code, response := postChannelStatus(t, engine, channel.Id, map[string]any{"status": status})
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, map[string]any{"id": float64(channel.Id), "status": float64(status)}, response["data"], "a caller without the new fields gets the old response")
		}
	}
	tagged := func(enable bool) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			path := "/api/channel/tag/disabled"
			if enable {
				path = "/api/channel/tag/enabled"
			}
			post(path, map[string]any{"tag": channel.GetTag()})(t, channel)
		}
	}
	keys := func(action string) func(*testing.T, *model.Channel) {
		return post("/api/channel/multi_key/manage", map[string]any{"action": action, "key_index": 0})
	}
	// edit resubmits the channel the way a form does, with other_info and a
	// version the client has no say in.
	edit := func(change func(body map[string]any)) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			encoded, err := common.Marshal(channel)
			require.NoError(t, err)
			body := map[string]any{}
			require.NoError(t, common.Unmarshal(encoded, &body))
			delete(body, "key")
			body["status_version"] = 99
			body["other_info"] = `{"source":"kept","status_operation_id":"op-forged"}`
			change(body)
			response := serveIMSRequest(t, engine, http.MethodPut, "/api/channel/", body)
			require.Equal(t, true, response["success"], response)
		}
	}
	consoleStatus := func(status int) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			response := serveIMSRequest(t, engine, http.MethodPut, "/api/channel/", map[string]any{"id": channel.Id, "status": status})
			require.Equal(t, true, response["success"], response)
		}
	}
	update := func(usingKey string, status int, trigger string) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			model.UpdateChannelStatus(channel.Id, usingKey, status, "changed", model.WithChannelStatusTrigger(trigger))
		}
	}
	locked := func(status int) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			_, err := model.UpdateChannelLocked(channel.Id, func(stored *model.Channel) error {
				stored.Status = status
				return nil
			})
			require.NoError(t, err)
		}
	}
	scheduled := func(status int) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			_, err := model.UpdateScheduledChannelLocked(t.Context(), channel.Id, func(stored *model.Channel) error {
				model.SetScheduledChannelKeyStatus(stored, 0, status, "scheduled")
				return nil
			})
			require.NoError(t, err)
		}
	}
	login := func(status int) func(*testing.T, *model.Channel) {
		return func(t *testing.T, channel *model.Channel) {
			require.NoError(t, model.UpdateTaskPluginChannelLocked(channel.Id, func(stored *model.Channel, _ []*model.Channel) error {
				stored.Status = status
				return nil
			}))
		}
	}
	oneKeyLeft := map[int]int{1: manual}

	for _, tc := range []struct {
		name       string
		status     int
		multiKey   bool
		keyStatus  map[int]int
		reason     string
		plugin     bool
		run        func(t *testing.T, channel *model.Channel)
		wantStatus int
		unchanged  bool
		byHand     bool // the stored status names no operation
	}{
		{name: "status route disables", status: enabled, run: status(manual), wantStatus: manual},
		{name: "status route enables", status: manual, run: status(enabled), wantStatus: enabled},
		{name: "status route takes over a disable of a sync client", status: manual, run: status(manual), wantStatus: manual},
		{name: "status route repeats a disable by hand", status: manual, byHand: true, run: status(manual), wantStatus: manual, unchanged: true},
		{name: "status route repeats an enable", status: enabled, run: status(enabled), wantStatus: enabled, unchanged: true},
		{name: "status route takes over key exhaustion", status: manual, multiKey: true, reason: exhausted, run: status(manual), wantStatus: manual},
		{name: "tag disable", status: enabled, run: tagged(false), wantStatus: manual},
		{name: "tag disable of a disabled channel", status: manual, run: tagged(false), wantStatus: manual},
		{name: "tag disable after key exhaustion", status: auto, multiKey: true, reason: exhausted, run: tagged(false), wantStatus: manual},
		{name: "tag enable", status: manual, run: tagged(true), wantStatus: enabled},
		{name: "tag enable of an enabled channel", status: enabled, run: tagged(true), wantStatus: enabled},
		{name: "edit with a new status", status: enabled, run: edit(func(body map[string]any) { body["status"] = manual }), wantStatus: manual},
		{name: "edit with a new status and no other_info", status: enabled, run: edit(func(body map[string]any) {
			body["status"] = manual
			delete(body, "other_info")
		}), wantStatus: manual},
		{name: "edit with the same status", status: enabled, run: edit(func(body map[string]any) { body["priority"] = 3 }), wantStatus: enabled, unchanged: true},
		{name: "edit takes over a disable of a sync client", status: manual, run: edit(func(map[string]any) {}), wantStatus: manual},
		// The body the console sends for each channel of a batch disable.
		{name: "console disable takes over a disable of a sync client", status: manual, run: consoleStatus(manual), wantStatus: manual},
		{name: "console disable repeats a disable by hand", status: manual, byHand: true, run: consoleStatus(manual), wantStatus: manual, unchanged: true},
		{name: "console disable", status: enabled, run: consoleStatus(manual), wantStatus: manual},
		{name: "system disable of a disabled channel", status: manual, run: update("", manual, ""), wantStatus: manual, unchanged: true},
		{name: "live request disable of a disabled channel", status: manual, run: update("", manual, model.ChannelStatusTriggerLiveRequest), wantStatus: manual, unchanged: true},
		{name: "edit without a status", status: manual, run: edit(func(body map[string]any) { delete(body, "status") }), wantStatus: manual, unchanged: true},
		{name: "automatic disable", status: enabled, run: update("key-one", auto, model.ChannelStatusTriggerLiveRequest), wantStatus: auto},
		{name: "automatic disable repeats", status: auto, run: update("key-one", auto, model.ChannelStatusTriggerLiveRequest), wantStatus: auto, unchanged: true},
		{name: "automatic disable of a manual one", status: manual, run: update("key-one", auto, model.ChannelStatusTriggerLiveRequest), wantStatus: manual, unchanged: true},
		{name: "automatic recovery", status: auto, run: update("key-one", enabled, model.ChannelStatusTriggerLiveRequest), wantStatus: enabled},
		{name: "one key fails", status: enabled, multiKey: true, run: update("key-one", auto, ""), wantStatus: enabled, unchanged: true},
		{name: "last key fails", status: enabled, multiKey: true, keyStatus: oneKeyLeft, run: update("key-one", auto, ""), wantStatus: auto},
		{name: "key recovers", status: auto, multiKey: true, keyStatus: map[int]int{0: auto, 1: auto}, reason: exhausted, run: update("key-one", enabled, ""), wantStatus: enabled},
		{name: "admin disables one key", status: enabled, multiKey: true, run: keys("disable_key"), wantStatus: enabled, unchanged: true},
		{name: "admin disables the last key", status: enabled, multiKey: true, keyStatus: oneKeyLeft, run: keys("disable_key"), wantStatus: manual},
		{name: "admin disables all keys", status: enabled, multiKey: true, run: keys("disable_all_keys"), wantStatus: manual},
		{name: "admin enables a key", status: auto, multiKey: true, keyStatus: map[int]int{0: auto, 1: auto}, reason: exhausted, run: keys("enable_key"), wantStatus: enabled},
		{name: "admin enables all keys", status: manual, multiKey: true, keyStatus: map[int]int{0: auto, 1: auto}, reason: exhausted, run: keys("enable_all_keys"), wantStatus: enabled},
		{name: "admin deletes the last enabled key", status: enabled, multiKey: true, keyStatus: oneKeyLeft, run: keys("delete_key"), wantStatus: manual},
		{name: "locked update changes the status", status: enabled, run: locked(auto), wantStatus: auto},
		{name: "locked update keeps the status", status: enabled, run: locked(enabled), wantStatus: enabled, unchanged: true},
		{name: "scheduled hook disables", status: enabled, run: scheduled(auto), wantStatus: auto},
		{name: "scheduled hook enables", status: auto, run: scheduled(enabled), wantStatus: enabled},
		{name: "scheduled hook keeps a manual disable", status: manual, run: scheduled(enabled), wantStatus: manual, unchanged: true},
		{name: "plugin login enables", status: auto, plugin: true, run: login(enabled), wantStatus: enabled},
		{name: "plugin login keeps the status", status: manual, plugin: true, run: login(manual), wantStatus: manual, unchanged: true},
		{name: "balance write", status: enabled, run: func(t *testing.T, channel *model.Channel) {
			_, err := model.UpdateChannelOtherInfo(channel.Id, func(stored *model.Channel) (map[string]any, error) {
				info := stored.GetOtherInfo()
				info["balance"] = 1
				stored.SetOtherInfo(info)
				return map[string]any{}, nil
			})
			require.NoError(t, err)
		}, wantStatus: enabled, unchanged: true},
	} {
		for _, cacheEnabled := range []bool{false, true} {
			t.Run(tc.name+"/cache="+strconv.FormatBool(cacheEnabled), func(t *testing.T) {
				common.MemoryCacheEnabled = cacheEnabled
				tag := t.Name()
				channel := model.Channel{Status: tc.status, Tag: &tag}
				if tc.multiKey {
					channel.Key = "key-one\nkey-two"
					channel.ChannelInfo = model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyStatusList: tc.keyStatus}
				}
				if tc.plugin {
					channel.Type = constant.ChannelTypeTaskPlugin
				}
				if tc.reason != "" {
					channel.SetOtherInfo(map[string]any{"status_reason": tc.reason})
				}
				operation := any("op-before")
				if tc.byHand {
					operation = nil
					channel.SetOtherInfo(map[string]any{"status_operation_id": ""})
				}
				before := newVersionedChannel(t, channel)

				tc.run(t, before)

				after := storedVersionedChannel(t, before.Id)
				assert.Equal(t, tc.wantStatus, after.Status)
				info := after.GetOtherInfo()
				assert.Equal(t, "kept", info["source"])
				if tc.unchanged {
					assert.Equal(t, int64(5), after.StatusVersion)
					assert.Equal(t, operation, info["status_operation_id"])
				} else {
					assert.Equal(t, int64(6), after.StatusVersion)
					assert.NotContains(t, info, "status_operation_id")
				}
				assert.Equal(t, tc.wantStatus == enabled, enabledAbilityCount(t, before.Id) > 0)
			})
		}
	}

	t.Run("a new or copied channel starts at zero", func(t *testing.T) {
		common.MemoryCacheEnabled = false
		origin := newVersionedChannel(t, model.Channel{Status: enabled})
		clone := *origin
		clone.Id = 0
		clones := []model.Channel{clone}
		require.NoError(t, model.BatchInsertChannels(clones))
		t.Cleanup(func() { require.NoError(t, clones[0].Delete()) })
		stored := storedVersionedChannel(t, clones[0].Id)
		assert.Zero(t, stored.StatusVersion)
		assert.NotContains(t, stored.GetOtherInfo(), "status_operation_id")
	})

	t.Run("a status write without the version is refused", func(t *testing.T) {
		common.MemoryCacheEnabled = false
		channel := newVersionedChannel(t, model.Channel{Status: enabled})
		for name, write := range map[string]func(query *gorm.DB) error{
			"column": func(query *gorm.DB) error { return query.Update("status", manual).Error },
			"map":    func(query *gorm.DB) error { return query.Updates(map[string]any{"status": manual}).Error },
			"struct": func(query *gorm.DB) error { return query.Updates(model.Channel{Status: manual}).Error },
		} {
			assert.ErrorIs(t, write(model.DB.Model(&model.Channel{}).Where("id = ?", channel.Id)), model.ErrChannelStatusWithoutVersion, name)
		}
		assert.Equal(t, channel, storedVersionedChannel(t, channel.Id))
	})
}
