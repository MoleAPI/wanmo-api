package service

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/google/uuid"
)

type IMSChannelEvent struct {
	EventID       string `json:"event_id"`
	EventType     string `json:"event_type"`
	ChannelID     int    `json:"channel_id"`
	ChannelName   string `json:"channel_name"`
	ChannelTag    string `json:"channel_tag"`
	ChannelGroup  string `json:"channel_group"`
	Models        string `json:"models"`
	Status        int    `json:"status"`
	Reason        string `json:"reason"`
	OutOfCredit   bool   `json:"out_of_credit"`
	ProviderScope bool   `json:"provider_scope"`
	OccurredAt    string `json:"occurred_at"`
}

type imsWebhookDelivery struct {
	event       IMSChannelEvent
	url, secret string
}

var imsWebhookQueue = make(chan imsWebhookDelivery, 256)
var imsWebhookStart sync.Once
var imsWebhookEmpty sync.Once
var imsWebhookFull sync.Once
var imsWebhookClient = &http.Client{
	Timeout: 3 * time.Second,
	// A redirect must not forward a signed event to a different destination.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// EmitIMSChannelEvent never waits for network I/O or queue space.
func EmitIMSChannelEvent(evt IMSChannelEvent) {
	common.OptionMapRWMutex.RLock()
	url := common.OptionMap[operation_setting.IMSWebhookURLOptionKey]
	secret := common.OptionMap[operation_setting.IMSWebhookSecretOptionKey]
	common.OptionMapRWMutex.RUnlock()
	if url == "" {
		imsWebhookEmpty.Do(func() { common.SysLog("IMS webhook is unconfigured; channel events dropped") })
		return
	}
	if evt.EventID == "" {
		evt.EventID = uuid.NewString()
	}
	if evt.OccurredAt == "" {
		evt.OccurredAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	imsWebhookStart.Do(func() {
		go func() {
			for delivery := range imsWebhookQueue {
				sendIMSChannelEvent(delivery)
			}
		}()
	})
	queueIMSChannelEvent(imsWebhookQueue, imsWebhookDelivery{event: evt, url: url, secret: secret})
}

func queueIMSChannelEvent(queue chan imsWebhookDelivery, delivery imsWebhookDelivery) {
	select {
	case queue <- delivery:
	default:
		imsWebhookFull.Do(func() { common.SysError("IMS webhook queue full; channel event dropped") })
	}
}

func sendIMSChannelEvent(delivery imsWebhookDelivery) {
	body, err := common.Marshal(delivery.event)
	if err != nil {
		common.SysError("IMS webhook event encoding failed")
		return
	}
	req, err := http.NewRequest(http.MethodPost, delivery.url, bytes.NewReader(body))
	if err != nil {
		common.SysError("IMS webhook request creation failed")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Wanmo-Event-Id", delivery.event.EventID)
	if delivery.secret != "" {
		mac := hmac.New(sha256.New, []byte(delivery.secret))
		_, _ = mac.Write(body)
		req.Header.Set("X-Wanmo-Signature", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
	}
	response, err := imsWebhookClient.Do(req)
	if err != nil {
		common.SysError("IMS webhook delivery failed")
		return
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		common.SysError("IMS webhook returned a non-success status")
	}
}

func NewIMSChannelEvent(channel *model.Channel, eventType, reason string, providerScope bool) IMSChannelEvent {
	return IMSChannelEvent{
		EventType: eventType, ChannelID: channel.Id, ChannelName: channel.Name,
		ChannelTag: channel.GetTag(), ChannelGroup: channel.Group, Models: channel.Models,
		Status: channel.Status, Reason: reason, OutOfCredit: IsOutOfCreditReason(reason), ProviderScope: providerScope,
	}
}
