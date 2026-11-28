package ratio_setting

import (
	"testing"

	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useGroupTierState loads the registry and group ratios a case runs against
// and restores the previous options afterwards.
func useGroupTierState(t *testing.T, tiers, groupRatio string) {
	t.Helper()
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(saved)) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{GroupTierOptionKey: tiers}))
	require.NoError(t, types.LoadFromJsonString(groupRatioMap, groupRatio))
}

// The registry and GroupRatio constrain each other: a change to either side
// is refused when the pair would break a tier rule (T2-1, T2-2), while a group
// outside the registry takes any non-negative ratio (T2-3).
func TestGroupTierRatioRules(t *testing.T) {
	const registry = `{
		"default":  {"tier": "default"},
		"discount": {"tier": "discount"},
		"relay":    {"tier": "relay"},
		"temp":     {"tier": "temp"},
		"free":     {"tier": "free"}
	}`
	const ratios = `{"default": 1, "discount": 0.8, "relay": 1.2, "temp": 0.1, "free": 0}`

	t.Run("group ratio changes", func(t *testing.T) {
		useGroupTierState(t, registry, ratios)
		for _, tc := range []struct {
			name    string
			ratios  string
			wantErr string
		}{
			{name: "current ratios", ratios: ratios},
			{name: "temp above standard price", ratios: `{"default": 1, "discount": 0.8, "relay": 1.2, "temp": 1.2, "free": 0}`, wantErr: "group temp"},
			{name: "temp at zero", ratios: `{"default": 1, "discount": 0.8, "relay": 1.2, "temp": 0, "free": 0}`, wantErr: "group temp"},
			{name: "discount at standard price", ratios: `{"default": 1, "discount": 1, "relay": 1.2, "temp": 0.1, "free": 0}`, wantErr: "group discount"},
			{name: "paid free group", ratios: `{"default": 1, "discount": 0.8, "relay": 1.2, "temp": 0.1, "free": 0.5}`, wantErr: "group free"},
			{name: "free group removed bills at 1", ratios: `{"default": 1, "discount": 0.8, "relay": 1.2, "temp": 0.1}`, wantErr: "group free"},
			{name: "default below standard price", ratios: `{"default": 0.9, "discount": 0.8, "relay": 1.2, "temp": 0.1, "free": 0}`, wantErr: "group default"},
			{name: "relay at zero", ratios: `{"default": 1, "discount": 0.8, "relay": 0, "temp": 0.1, "free": 0}`, wantErr: "group relay"},
			{name: "unregistered lane group", ratios: `{"default": 1, "discount": 0.8, "relay": 1.2, "temp": 0.1, "free": 0, "a7-xxx-glm": 3.7}`},
			{name: "negative ratio", ratios: `{"default": 1, "discount": 0.8, "relay": 1.2, "temp": 0.1, "free": 0, "a7-xxx-glm": -1}`, wantErr: "not less than 0"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := CheckGroupRatio(tc.ratios)
				if tc.wantErr == "" {
					assert.NoError(t, err)
					return
				}
				assert.ErrorContains(t, err, tc.wantErr)
			})
		}
	})

	t.Run("registry changes", func(t *testing.T) {
		useGroupTierState(t, `{}`, `{"default": 1, "half": 0.5, "zero": 0, "lane": 2}`)
		for _, tc := range []struct {
			name    string
			tiers   string
			wantErr string
		}{
			{name: "empty registry", tiers: `{}`},
			{name: "free tier on a paid group", tiers: `{"half": {"tier": "free"}}`, wantErr: "group half"},
			{name: "free tier on a zero group", tiers: `{"zero": {"tier": "free"}}`},
			{name: "temp tier on a half price group", tiers: `{"half": {"tier": "temp"}}`},
			{name: "discount tier on an unpriced group", tiers: `{"missing": {"tier": "discount"}}`, wantErr: "group missing"},
			{name: "default tier on a marked up group", tiers: `{"lane": {"tier": "default"}}`, wantErr: "group lane"},
			{name: "default tier with an explicit override", tiers: `{"lane": {"tier": "default", "allow_default_ratio_override": true}}`},
			{name: "custom tier", tiers: `{"lane": {"tier": "custom"}}`},
			{name: "unknown tier", tiers: `{"lane": {"tier": "premium"}}`, wantErr: "unknown tier"},
			{name: "malformed", tiers: `[]`, wantErr: "group tier registry must be a JSON object"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := CheckGroupTiers(tc.tiers, "")
				if tc.wantErr == "" {
					assert.NoError(t, err)
					return
				}
				assert.ErrorContains(t, err, tc.wantErr)
			})
		}
	})
}

// The catalog shows tiers of public registered groups only, and nothing at
// all when there are none; IMS sees a new version whenever an entry changes.
func TestGroupTierReaders(t *testing.T) {
	useGroupTierState(t, `{}`, `{"default": 1, "temp": 0.1, "relay": 1.2}`)
	emptyVersion := TiersVersion()
	assert.Nil(t, PublicGroupTiers([]string{"default", "temp", "relay"}))

	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{GroupTierOptionKey: `{
		"temp":  {"tier": "temp", "public": true, "display_order": 3},
		"relay": {"tier": "relay", "public": false}
	}`}))
	assert.Equal(t, map[string]string{"temp": "temp"}, PublicGroupTiers([]string{"default", "temp", "relay"}))
	assert.Nil(t, PublicGroupTiers([]string{"default", "relay"}))
	entry, ok := GetGroupTier("temp")
	require.True(t, ok)
	assert.Equal(t, GroupTierEntry{Tier: TierTemp, Public: true, DisplayOrder: 3}, entry)
	_, ok = GetGroupTier("default")
	assert.False(t, ok, "an unregistered group is custom")

	version := TiersVersion()
	assert.NotEqual(t, emptyVersion, version)
	assert.Equal(t, version, TiersVersion(), "the version is stable while the registry is")
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{GroupTierOptionKey: `{
		"temp":  {"tier": "temp", "public": true, "display_order": 4},
		"relay": {"tier": "relay", "public": false}
	}`}))
	assert.NotEqual(t, version, TiersVersion())

	// A write carrying the version it read must find that version current.
	current := TiersVersion()
	next := `{"temp": {"tier": "temp", "public": true}}`
	assert.NoError(t, CheckGroupTiers(next, current))
	assert.ErrorIs(t, CheckGroupTiers(next, version), ErrGroupTiersConflict)
	assert.NoError(t, CheckGroupTiers(next, ""), "no version keeps the old contract")
}
