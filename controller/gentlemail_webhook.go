package controller

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

func GentleMailWebhook(c *gin.Context) {
	common.OptionMapRWMutex.RLock()
	secret := common.OptionMap["GentleMailWebhookSecret"]
	common.OptionMapRWMutex.RUnlock()
	if secret == "" {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	now := time.Now()
	timestamp := c.GetHeader("X-GentleMail-Timestamp")
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || seconds < now.Unix()-300 || seconds > now.Unix()+300 {
		c.Status(http.StatusUnauthorized)
		return
	}
	encodedSignature, ok := strings.CutPrefix(c.GetHeader("X-GentleMail-Signature"), "v1=")
	if !ok || len(encodedSignature) != sha256.Size*2 {
		c.Status(http.StatusUnauthorized)
		return
	}
	signature, err := hex.DecodeString(encodedSignature)
	if err != nil {
		c.Status(http.StatusUnauthorized)
		return
	}

	ctx, cancel := context.WithDeadline(c.Request.Context(), now.Add(8*time.Second))
	defer cancel()
	// The documented text limit is 200,000 characters, plus event metadata.
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 2<<20))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			c.Status(http.StatusRequestEntityTooLarge)
			return
		}
		c.Status(http.StatusBadRequest)
		return
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(mac, timestamp+".")
	_, _ = mac.Write(body)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		c.Status(http.StatusUnauthorized)
		return
	}

	var event struct {
		ID    string `json:"id"`
		Event string `json:"event"`
		Data  struct {
			Webhook  string `json:"webhook"`
			ID       string `json:"id"`
			ThreadID string `json:"thread_id"`
			Mailbox  struct {
				Address string `json:"address"`
			} `json:"mailbox"`
		} `json:"data"`
	}
	if err := common.Unmarshal(body, &event); err != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	headerEvent := c.GetHeader("X-GentleMail-Event")
	headerDelivery := c.GetHeader("X-GentleMail-Delivery")
	if headerEvent == "ping" && event.Data.Webhook != "" && (event.Event == "" || event.Event == headerEvent) &&
		(event.ID == "" || event.ID == headerDelivery) {
		c.Status(http.StatusNoContent)
		return
	}
	if event.ID == "" || len(event.ID) > 128 || event.ID != headerDelivery || event.Event != headerEvent {
		c.Status(http.StatusBadRequest)
		return
	}
	switch event.Event {
	case "message.sent":
		// Outgoing mail can contain account verification and reset credentials.
		c.Status(http.StatusNoContent)
	case "message.received":
		if event.Data.ID == "" || len(event.Data.ID) > 128 || len(event.Data.ThreadID) > 128 ||
			event.Data.Mailbox.Address == "" || len(event.Data.Mailbox.Address) > 320 {
			c.Status(http.StatusBadRequest)
			return
		}
		err := model.StoreGentleMailDelivery(ctx, &model.GentleMailDelivery{
			DeliveryID: event.ID,
			MessageID:  event.Data.ID,
			ThreadID:   event.Data.ThreadID,
			Mailbox:    event.Data.Mailbox.Address,
			ReceivedAt: now.UTC(),
			Payload:    model.LongText(body),
		})
		if err != nil {
			common.SysError("Failed to store GentleMail webhook delivery")
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Status(http.StatusNoContent)
	default:
		c.Status(http.StatusBadRequest)
	}
}
