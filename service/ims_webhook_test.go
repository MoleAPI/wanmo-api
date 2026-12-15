package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIMSWebhookDispatchAndChannelTransitions(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	common.MemoryCacheEnabled = false
	monitor := operation_setting.GetMonitorSetting()
	savedMonitor, savedOptions, savedMaster := *monitor, common.OptionMap, common.IsMasterNode
	monitor.ChannelStatusNotifyEnabled = false
	common.IsMasterNode = false
	t.Cleanup(func() {
		*monitor = savedMonitor
		common.OptionMapRWMutex.Lock()
		common.OptionMap = savedOptions
		common.OptionMapRWMutex.Unlock()
		common.IsMasterNode = savedMaster
	})
	type received struct {
		event                      IMSChannelEvent
		signature, contentType, id string
		body                       []byte
	}
	events := make(chan received, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		var evt IMSChannelEvent
		if common.Unmarshal(body, &evt) != nil {
			w.WriteHeader(400)
			return
		}
		events <- received{evt, r.Header.Get("X-Wanmo-Signature"), r.Header.Get("Content-Type"), r.Header.Get("X-Wanmo-Event-Id"), body}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	common.OptionMapRWMutex.Lock()
	common.OptionMap = map[string]string{operation_setting.IMSWebhookURLOptionKey: server.URL, operation_setting.IMSWebhookSecretOptionKey: "test-signing-secret"}
	common.OptionMapRWMutex.Unlock()
	tag := "ims-lane"
	channel := &model.Channel{Name: "lane", Models: "model-a", Group: "lane-a", Tag: &tag, Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, channel.AddAbilities(db))
	reason := "insufficient user quota"
	DisableChannel(*types.NewChannelError(channel.Id, channel.Type, channel.Name, false, "", true), reason)
	DisableChannel(*types.NewChannelError(channel.Id, channel.Type, channel.Name, false, "", true), reason)
	EnableChannel(channel.Id, "", channel.Name)
	EnableChannel(channel.Id, "", channel.Name)
	channel.Status = common.ChannelStatusEnabled
	EmitIMSChannelEvent(NewIMSChannelEvent(channel, "out_of_credit", reason, true))
	seenIDs := map[string]bool{}
	for _, kind := range []string{"disabled", "enabled", "out_of_credit"} {
		select {
		case got := <-events:
			assert.Equal(t, kind, got.event.EventType)
			assert.Equal(t, channel.Id, got.event.ChannelID)
			assert.Equal(t, tag, got.event.ChannelTag)
			assert.Equal(t, "lane-a", got.event.ChannelGroup)
			assert.Equal(t, "model-a", got.event.Models)
			assert.Equal(t, kind != "enabled", got.event.OutOfCredit)
			assert.Equal(t, kind == "out_of_credit", got.event.ProviderScope)
			if kind == "disabled" {
				assert.Equal(t, common.ChannelStatusAutoDisabled, got.event.Status)
			}
			assert.Equal(t, "application/json", got.contentType)
			require.NotEmpty(t, got.id)
			assert.Equal(t, got.id, got.event.EventID)
			assert.False(t, seenIDs[got.id])
			seenIDs[got.id] = true
			_, err := time.Parse(time.RFC3339Nano, got.event.OccurredAt)
			assert.NoError(t, err)
			mac := hmac.New(sha256.New, []byte("test-signing-secret"))
			_, _ = mac.Write(got.body)
			assert.Equal(t, fmt.Sprintf("sha256=%x", mac.Sum(nil)), got.signature)
		case <-time.After(3 * time.Second):
			t.Fatal("channel event was not delivered")
		}
	}
	select {
	case extra := <-events:
		t.Fatalf("duplicate transition event: %+v", extra.event)
	default:
	}
	assert.True(t, model.IsSensitiveOptionKey(operation_setting.IMSWebhookSecretOptionKey))
}

func TestIMSWebhookDropsWithoutBlocking(t *testing.T) {
	queue := make(chan imsWebhookDelivery, 256)
	for range cap(queue) {
		queue <- imsWebhookDelivery{}
	}
	done := make(chan struct{})
	go func() { queueIMSChannelEvent(queue, imsWebhookDelivery{}); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a full webhook queue blocked the relay")
	}
	assert.Len(t, queue, 256)
	common.OptionMapRWMutex.Lock()
	saved := common.OptionMap
	common.OptionMap = map[string]string{}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() { common.OptionMapRWMutex.Lock(); common.OptionMap = saved; common.OptionMapRWMutex.Unlock() })
	EmitIMSChannelEvent(IMSChannelEvent{EventType: "disabled"})
	assert.Empty(t, imsWebhookQueue)
}

func TestIMSWebhookUnsignedAndRedirect(t *testing.T) {
	redirected := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected = true }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("X-Wanmo-Signature"))
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	sendIMSChannelEvent(imsWebhookDelivery{url: source.URL, event: IMSChannelEvent{EventID: "unsigned"}})
	assert.False(t, redirected)
}
