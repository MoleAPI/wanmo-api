package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidSubscriptionTierKey(t *testing.T) {
	for _, key := range []string{"", "starter", "pro", "team"} {
		assert.True(t, validSubscriptionTierKey(key), key)
	}
	for _, key := range []string{"basic", "Starter", "enterprise"} {
		assert.False(t, validSubscriptionTierKey(key), key)
	}
}
