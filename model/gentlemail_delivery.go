package model

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type GentleMailDelivery struct {
	DeliveryID string `gorm:"size:128;primaryKey"`
	MessageID  string `gorm:"size:128;index;not null"`
	ThreadID   string `gorm:"size:128;index"`
	Mailbox    string `gorm:"size:320;not null"`
	ReceivedAt time.Time
	// The signed event contains the message text and attachment metadata.
	Payload LongText `gorm:"not null"`
}

func StoreGentleMailDelivery(ctx context.Context, delivery *GentleMailDelivery) error {
	// The payload can contain private mail and must not appear in SQL logs.
	return DB.WithContext(ctx).Session(&gorm.Session{Logger: DB.Logger.LogMode(logger.Silent)}).
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "delivery_id"}}, DoNothing: true}).
		Create(delivery).Error
}
