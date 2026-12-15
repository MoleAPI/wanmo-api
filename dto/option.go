package dto

import (
	"encoding/json"
	"github.com/QuantumNous/new-api/common"
)

// OptionUpdateRequest is the request body for PUT /api/option/.
type OptionUpdateRequest struct {
	singleFieldsPresent bool
	Atomic              json.RawMessage `json:"atomic,omitempty"`
	Options             json.RawMessage `json:"options,omitempty"`
	Expected            json.RawMessage `json:"expected,omitempty"`
	Key                 string          `json:"key"`
	Value               any             `json:"value"`
	// ExpectedVersion is the version the writer read, checked by the options
	// that keep one (group_tier_setting.tiers). Empty skips the check.
	ExpectedVersion string `json:"expected_version,omitempty"`
}

func (r *OptionUpdateRequest) HasSingleFields() bool { return r.singleFieldsPresent }

func (r *OptionUpdateRequest) UnmarshalJSON(data []byte) error {
	type request OptionUpdateRequest
	var decoded request
	if err := common.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := common.Unmarshal(data, &fields); err != nil {
		return err
	}
	*r = OptionUpdateRequest(decoded)
	for _, key := range []string{"key", "value", "expected_version"} {
		if _, found := fields[key]; found {
			r.singleFieldsPresent = true
		}
	}
	return nil
}
