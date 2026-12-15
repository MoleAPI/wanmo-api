package controller

import (
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"

	"github.com/go-fuego/fuego"
)

// ChannelStatusRequest is the body of POST /api/channel/:id/status, the
// MoleAPI route that IMS calls to switch a channel on or off.
type ChannelStatusRequest struct {
	Status int `json:"status"`
}

// ChannelStatusData is the channel status as stored after the request.
type ChannelStatusData struct {
	Id     int `json:"id"`
	Status int `json:"status"`
}

// SetChannelStatus enables (1) or manually disables (2) one channel. It writes
// the status and its reason only; every other field of the channel stays as
// it is. An operator enable is the one way out of a manual disable.
func SetChannelStatus(c fuego.ContextWithBody[ChannelStatusRequest]) (*dto.Response[ChannelStatusData], error) {
	id, err := c.PathParamIntErr("id")
	if err != nil || id <= 0 {
		return dto.Fail[ChannelStatusData]("Invalid parameters")
	}
	req, err := c.Body()
	if err != nil || (req.Status != common.ChannelStatusEnabled && req.Status != common.ChannelStatusManuallyDisabled) {
		return dto.Fail[ChannelStatusData]("Invalid parameters")
	}
	ginCtx := dto.GinCtx(c)
	if _, err := model.GetChannelById(id, false); err != nil {
		return dto.Fail[ChannelStatusData]("Channel not found")
	}
	reason := fmt.Sprintf("manual:%s", ginCtx.GetString("username"))
	changed := model.UpdateChannelStatus(id, "", req.Status, reason, model.WithChannelStatusTrigger(model.ChannelStatusTriggerManual))
	stored, err := model.GetChannelById(id, false)
	if err != nil {
		return dto.Fail[ChannelStatusData](err.Error())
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
	return dto.Ok(ChannelStatusData{Id: id, Status: stored.Status})
}
