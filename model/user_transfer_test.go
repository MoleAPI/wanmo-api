package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReferralAndWalletBalances(t *testing.T) {
	enabled, rate, limit, unit := common.ReferralCommissionEnabled, common.ReferralCommissionPercent, common.ReferralCommissionMaxRecharges, common.QuotaPerUnit
	t.Cleanup(func() {
		common.ReferralCommissionEnabled, common.ReferralCommissionPercent = enabled, rate
		common.ReferralCommissionMaxRecharges, common.QuotaPerUnit = limit, unit
	})
	common.ReferralCommissionEnabled, common.ReferralCommissionPercent = true, 10
	common.ReferralCommissionMaxRecharges, common.QuotaPerUnit = 1, 500000
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := useSettlementMatrixDB(t, dialect, &User{}, &ReferralCommission{}, &Log{})
			if dialect != common.DatabaseTypeSQLite {
				pool, err := db.DB()
				require.NoError(t, err)
				pool.SetMaxOpenConns(2)
				pool.SetMaxIdleConns(2)
				// Open both connections before the two settlements start.
				conn, err := pool.Conn(t.Context())
				require.NoError(t, err)
				require.NoError(t, pool.Ping())
				require.NoError(t, conn.Close())
			}
			inviter := User{Username: "sender", AffCode: "a", AffQuota: 500000, Quota: 7}
			require.NoError(t, db.Create(&inviter).Error)
			invitee := User{Username: "receiver", AffCode: "b", InviterId: inviter.Id, Quota: common.MaxWalletQuota}
			require.NoError(t, db.Create(&invitee).Error)

			start := make(chan struct{})
			results := make(chan error, 2)
			for i := range 2 {
				go func() {
					<-start
					results <- CreditReferralCommission(invitee.Id, 1.15, "epay", i+1)
				}()
			}
			close(start)
			for range 2 {
				assert.NoError(t, <-results)
			}
			var credits []ReferralCommission
			require.NoError(t, db.Find(&credits).Error)
			require.Len(t, credits, 1)
			assert.Equal(t, 57500, credits[0].CommissionQuota)
			require.NoError(t, db.First(&inviter, inviter.Id).Error)
			assert.Equal(t, 1, inviter.AffCount)
			assert.Equal(t, 557500, inviter.AffQuota)

			useUserCacheMiniRedis(t)
			require.NoError(t, populateUserCache(inviter))
			require.NoError(t, inviter.TransferAffQuotaToQuota(500000))
			cached, err := cacheGetUserBase(inviter.Id)
			require.NoError(t, err)
			assert.Equal(t, 500007, cached.Quota)
			_, err = TransferQuotaBetweenUsers(inviter.Id, invitee.Id, 1)
			assert.ErrorIs(t, err, ErrWalletQuotaLimitExceeded)
			require.NoError(t, db.First(&inviter, inviter.Id).Error)
			assert.Equal(t, 500007, inviter.Quota)
			assert.Equal(t, 57500, inviter.AffQuota)
			require.NoError(t, db.Model(&invitee).Update("aff_quota", 500000).Error)
			assert.ErrorIs(t, invitee.TransferAffQuotaToQuota(500000), ErrWalletQuotaLimitExceeded)
			require.NoError(t, db.First(&invitee, invitee.Id).Error)
			assert.Equal(t, common.MaxWalletQuota, invitee.Quota)
			assert.Equal(t, 500000, invitee.AffQuota)
		})
	}
}

// TransferQuotaBetweenUsers must move quota atomically, refuse to overspend, and
// reject self-transfers. These are accounting invariants: a failed transfer must
// leave both balances untouched.
func TestTransferQuotaBetweenUsers(t *testing.T) {
	truncateTables(t)

	sender := &User{Username: "sender", AffCode: "affsender", Quota: 1000}
	receiver := &User{Username: "receiver", AffCode: "affreceiver", Quota: 200}
	require.NoError(t, DB.Create(sender).Error)
	require.NoError(t, DB.Create(receiver).Error)

	t.Run("sufficient balance moves quota", func(t *testing.T) {
		after, err := TransferQuotaBetweenUsers(sender.Id, receiver.Id, 300)
		require.NoError(t, err)
		assert.Equal(t, 700, after)

		var s, r User
		require.NoError(t, DB.First(&s, sender.Id).Error)
		require.NoError(t, DB.First(&r, receiver.Id).Error)
		assert.Equal(t, 700, s.Quota)
		assert.Equal(t, 500, r.Quota)
	})

	t.Run("insufficient balance is rejected with no mutation", func(t *testing.T) {
		_, err := TransferQuotaBetweenUsers(sender.Id, receiver.Id, 10000)
		require.ErrorIs(t, err, ErrInsufficientQuota)

		var s, r User
		require.NoError(t, DB.First(&s, sender.Id).Error)
		require.NoError(t, DB.First(&r, receiver.Id).Error)
		assert.Equal(t, 700, s.Quota)
		assert.Equal(t, 500, r.Quota)
	})

	t.Run("self-transfer is rejected", func(t *testing.T) {
		_, err := TransferQuotaBetweenUsers(sender.Id, sender.Id, 100)
		require.Error(t, err)
	})

	t.Run("non-positive amount is rejected", func(t *testing.T) {
		_, err := TransferQuotaBetweenUsers(sender.Id, receiver.Id, 0)
		require.Error(t, err)
	})
}
