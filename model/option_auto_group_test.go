package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateOptionValueRejectsInvalidMaxTokenAutoGroups(t *testing.T) {
	for _, value := range []string{"", "0", "-1", "1.5", "invalid"} {
		t.Run(value, func(t *testing.T) {
			assert.Error(t, validateOptionValue("MaxTokenAutoGroups", value))
		})
	}
	require.NoError(t, validateOptionValue("MaxTokenAutoGroups", "999999"))
}

func TestValidateOptionValueRejectsSystemTaskRetentionBelowOneDay(t *testing.T) {
	for _, value := range []string{"", "0", "-1", "1.5", "invalid"} {
		t.Run(value, func(t *testing.T) {
			assert.Error(t, validateOptionValue("system_task_setting.retention_days", value))
		})
	}
	require.NoError(t, validateOptionValue("system_task_setting.retention_days", "1"))
	require.NoError(t, validateOptionValue("system_task_setting.retention_days", "30"))
}

func TestAutoGroupsRejectInvalidUpdates(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := useSettlementMatrixDB(t, dialect, &Option{}, &SystemTask{})
			original := setting.AutoGroups2JsonString()
			optionMap := common.OptionMap
			common.OptionMap = map[string]string{}
			t.Cleanup(func() {
				common.OptionMap = optionMap
				require.NoError(t, setting.UpdateAutoGroupsByJsonString(original))
			})

			const valid = `["vip","default"]`
			require.NoError(t, UpdateOption("AutoGroups", valid))
			groups := setting.GetAutoGroups()
			groups[0] = "changed"
			for _, invalid := range []string{`[`, `{"bad":true}`, `null`, `["vip",null]`, `[1]`} {
				require.Error(t, UpdateOption("AutoGroups", invalid))
				require.Error(t, UpdateOptionsBulk(map[string]string{"AutoGroups": invalid}))
				require.Error(t, updateOptionMap("AutoGroups", invalid))
			}
			assert.Equal(t, valid, requireOptionValue(t, db, "AutoGroups"))
			assert.Equal(t, valid, common.OptionMap["AutoGroups"])
			assert.Equal(t, []string{"vip", "default"}, setting.GetAutoGroups())
			require.NoError(t, UpdateOption("AutoGroups", "[]"))
			assert.JSONEq(t, "[]", setting.AutoGroups2JsonString())
		})
	}
}
