package model

import "gorm.io/gorm/clause"

type WaitlistEntry struct {
	ID        int    `json:"id" gorm:"primaryKey"`
	Email     string `json:"email" gorm:"size:254;not null;uniqueIndex"`
	Locale    string `json:"locale" gorm:"size:35;not null"`
	Source    string `json:"source" gorm:"size:128"`
	CreatedAt int64  `json:"created_at" gorm:"autoCreateTime"`
}

func (entry *WaitlistEntry) Insert() error {
	return DB.Clauses(clause.OnConflict{DoNothing: true}).Create(entry).Error
}

func WaitlistAfter(id int) ([]WaitlistEntry, error) {
	var entries []WaitlistEntry
	err := DB.Where("id > ?", id).Order("id").Limit(500).Find(&entries).Error
	return entries, err
}
