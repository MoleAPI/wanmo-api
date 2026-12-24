package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
)

type optionBatchItem struct {
	Key      string          `json:"key"`
	Value    json.RawMessage `json:"value"`
	Expected json.RawMessage `json:"expected,omitempty"`
}

type optionConflictResponse struct {
	Code    string  `json:"code"`
	Key     string  `json:"key"`
	Current *string `json:"current"`
}

// Fuego applies its default status before transforming the response.
func (r *optionConflictResponse) OutTransform(ctx context.Context) error {
	ctx.(*gin.Context).Status(http.StatusConflict)
	return nil
}

// UpdateOptions preserves the single-option API and explicitly selects batches.
func UpdateOptions(c fuego.ContextWithBody[dto.OptionUpdateRequest]) (any, error) {
	request, err := c.Body()
	if err != nil {
		return dto.FailMsg("Invalid parameters")
	}
	if len(request.Atomic) == 0 && len(request.Options) == 0 && len(request.Expected) == 0 {
		return updateSingleOption(c, request)
	}
	if !bytes.Equal(bytes.TrimSpace(request.Atomic), []byte("true")) || request.HasSingleFields() || request.Key != "" || request.Value != nil || request.ExpectedVersion != "" {
		return dto.FailMsg("Invalid parameters")
	}
	var items, expectations []optionBatchItem
	if common.Unmarshal(request.Options, &items) != nil || len(items) == 0 {
		return dto.FailMsg("Invalid parameters")
	}
	if len(request.Expected) > 0 && (common.Unmarshal(request.Expected, &expectations) != nil || expectations == nil) {
		return dto.FailMsg("Invalid parameters")
	}
	ginCtx := dto.GinCtx(c)
	// Authorize the complete request before inspecting any current option value.
	for i, list := range [][]optionBatchItem{items, expectations} {
		for _, item := range list {
			allowed := syncAllowedOptionKeys[item.Key] || i == 1 && item.Key == "GroupGroupRatio" // compare only, never write
			if middleware.AuthenticatedViaSyncToken(ginCtx) && !allowed {
				return dto.FailMsg("Unauthorized, insufficient privileges")
			}
			if !middleware.AuthenticatedViaSyncToken(ginCtx) && dto.UserRole(c) < common.RoleRootUser {
				return dto.FailMsg("Unauthorized, insufficient privileges")
			}
		}
	}
	values := make(map[string]string, len(items))
	expected := make(map[string]json.RawMessage)
	keys := make([]string, 0, len(items))
	for _, item := range items {
		if _, duplicate := values[item.Key]; duplicate || item.Key == "" {
			return dto.FailMsg("Invalid parameters")
		}
		value, err := optionBatchValue(item.Value)
		if err != nil {
			return dto.FailMsg("Invalid parameters")
		}
		values[item.Key] = value
		keys = append(keys, item.Key)
		if len(item.Expected) > 0 {
			if len(request.Expected) > 0 {
				return dto.FailMsg("Invalid parameters")
			}
			expected[item.Key] = item.Expected
		}
	}
	for _, item := range expectations {
		_, written := values[item.Key]
		_, duplicate := expected[item.Key]
		// A key that is only compared must be one GET exposes.
		if !written && (item.Key == "" || model.IsSensitiveOptionKey(item.Key)) || duplicate || len(item.Value) == 0 || len(item.Expected) > 0 {
			return dto.FailMsg("Invalid parameters")
		}
		expected[item.Key] = item.Value
	}
	for _, raw := range expected {
		if !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			if _, err := optionBatchValue(raw); err != nil {
				return dto.FailMsg("Invalid parameters")
			}
		}
	}
	err = model.UpdateOptionsAtomic(values, expected, func() error {
		for _, key := range keys {
			if err := validateOptionUpdate(dto.OptionUpdateRequest{Key: key, Value: values[key]}); err != nil {
				return err
			}
		}
		return nil
	})
	var conflict *model.OptionConflictError
	if errors.As(err, &conflict) {
		return &optionConflictResponse{"OPTION_CONFLICT", conflict.Key, conflict.Current}, nil
	}
	if err != nil {
		// Validators and database drivers can include submitted secrets in errors.
		return dto.FailMsg("Failed to save option")
	}
	recordManageAudit(ginCtx, "option.update", map[string]any{"keys": keys})
	return struct {
		Success bool     `json:"success"`
		Atomic  bool     `json:"atomic"`
		Applied []string `json:"applied"`
	}{true, true, keys}, nil
}

func optionBatchValue(raw json.RawMessage) (string, error) {
	var value json.RawMessage
	if len(raw) == 0 || common.Unmarshal(raw, &value) != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return "", errors.New("invalid option value")
	}
	if common.GetJsonType(value) == "string" {
		var text string
		err := common.Unmarshal(value, &text)
		return text, err
	}
	return string(bytes.TrimSpace(value)), nil
}
