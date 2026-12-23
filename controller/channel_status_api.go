package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
)

const maxStatusOperationIDLength = 64

// ChannelStatusRequest is the body of POST /api/channel/:id/status, the
// MoleAPI route that IMS calls to switch a channel on or off.
type ChannelStatusRequest struct {
	Status int `json:"status"`
	// ExpectedVersion makes the write conditional on the stored status_version.
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	// OperationId names a conditional write, so a caller can recognize its own.
	OperationId string `json:"operation_id,omitempty"`
}

// ChannelStatusData is the channel status as stored after the request. The
// version is set for a request that names an expected version, and the
// operation and changed for one that was accepted.
type ChannelStatusData struct {
	Id            int     `json:"id"`
	Status        int     `json:"status"`
	StatusVersion *int64  `json:"status_version,omitempty"`
	OperationId   *string `json:"operation_id,omitempty"`
	Changed       *bool   `json:"changed,omitempty"`
}

// ChannelStatusResponse answers 409 when the stored version is not the
// expected one.
type ChannelStatusResponse struct {
	dto.Response[ChannelStatusData]
	conflict bool
}

// Fuego applies its default status before transforming the response.
func (r *ChannelStatusResponse) OutTransform(ctx context.Context) error {
	if r.conflict {
		ctx.(*gin.Context).Status(http.StatusConflict)
	}
	return nil
}

func failChannelStatus(message string) (*ChannelStatusResponse, error) {
	return &ChannelStatusResponse{Response: dto.Response[ChannelStatusData]{Message: message}}, nil
}

// SetChannelStatus enables (1) or manually disables (2) one channel. It writes
// the status and its reason only; every other field of the channel stays as
// it is. An operator enable is the one way out of a manual disable. With
// expected_version it writes only while the database still holds that
// status_version.
func SetChannelStatus(c fuego.ContextWithBody[ChannelStatusRequest]) (*ChannelStatusResponse, error) {
	id, err := c.PathParamIntErr("id")
	if err != nil || id <= 0 {
		return failChannelStatus("Invalid parameters")
	}
	req, err := c.Body()
	if err != nil || (req.Status != common.ChannelStatusEnabled && req.Status != common.ChannelStatusManuallyDisabled) {
		return failChannelStatus("Invalid parameters")
	}
	if utf8.RuneCountInString(req.OperationId) > maxStatusOperationIDLength ||
		(req.ExpectedVersion == nil && req.OperationId != "") ||
		(req.ExpectedVersion != nil && *req.ExpectedVersion < 0) {
		return failChannelStatus("Invalid parameters")
	}
	ginCtx := dto.GinCtx(c)
	if _, err := model.GetChannelById(id, false); err != nil {
		return failChannelStatus("Channel not found")
	}
	reason := fmt.Sprintf("manual:%s", ginCtx.GetString("username"))
	var stored *model.Channel
	var changed, conflict bool
	if req.ExpectedVersion != nil {
		stored, changed, err = model.SetChannelStatusAtVersion(id, req.Status, reason, *req.ExpectedVersion, req.OperationId)
		conflict = errors.Is(err, model.ErrChannelStatusVersionConflict)
	} else {
		changed = model.UpdateChannelStatus(id, "", req.Status, reason, model.WithChannelStatusTrigger(model.ChannelStatusTriggerManual))
		stored, err = model.GetChannelById(id, false)
	}
	if err != nil && !conflict {
		return failChannelStatus(err.Error())
	}
	if changed && stored.Status != common.ChannelStatusEnabled {
		closeActiveChannelWebSockets([]int{id})
	}
	recordManageAudit(ginCtx, "channel.status_api", map[string]any{
		"id":      id,
		"name":    stored.Name,
		"status":  req.Status,
		"changed": changed,
	})
	data := ChannelStatusData{Id: id, Status: stored.Status}
	if req.ExpectedVersion != nil {
		data.StatusVersion = &stored.StatusVersion
	}
	if conflict {
		return &ChannelStatusResponse{Response: dto.Response[ChannelStatusData]{Message: "Channel status version conflict", Data: data}, conflict: true}, nil
	}
	if req.ExpectedVersion != nil {
		operation := stored.GetStatusOperation()
		data.OperationId, data.Changed = &operation, &changed
	}
	return &ChannelStatusResponse{Response: dto.Response[ChannelStatusData]{Success: true, Data: data}}, nil
}
