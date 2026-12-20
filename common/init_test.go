package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBackgroundIntervals(t *testing.T) {
	sync, batch := SyncFrequency, BatchUpdateInterval
	t.Cleanup(func() { SyncFrequency, BatchUpdateInterval = sync, batch })

	for _, value := range []string{"", "invalid", "0", "-1", "9223372037"} {
		t.Setenv("SYNC_FREQUENCY", value)
		t.Setenv("BATCH_UPDATE_INTERVAL", value)
		initBackgroundIntervals()
		assert.Equal(t, 60, SyncFrequency, "SYNC_FREQUENCY=%q", value)
		assert.Equal(t, 5, BatchUpdateInterval, "BATCH_UPDATE_INTERVAL=%q", value)
	}

	t.Setenv("SYNC_FREQUENCY", "30")
	t.Setenv("BATCH_UPDATE_INTERVAL", "1")
	initBackgroundIntervals()
	assert.Equal(t, 30, SyncFrequency)
	assert.Equal(t, 1, BatchUpdateInterval)
}
