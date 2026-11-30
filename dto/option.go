package dto

// OptionUpdateRequest is the request body for PUT /api/option/.
type OptionUpdateRequest struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
	// ExpectedVersion is the version the writer read, checked by the options
	// that keep one (group_tier_setting.tiers). Empty skips the check.
	ExpectedVersion string `json:"expected_version,omitempty"`
}
