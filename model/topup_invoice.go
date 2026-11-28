package model

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type TopUpInvoiceDetails struct {
	Name       string `json:"name" gorm:"size:120"`
	Email      string `json:"email" gorm:"size:254"`
	Company    string `json:"company" gorm:"size:160"`
	TaxID      string `json:"tax_id" gorm:"size:80"`
	Address    string `json:"address" gorm:"size:240"`
	City       string `json:"city" gorm:"size:100"`
	State      string `json:"state" gorm:"size:100"`
	PostalCode string `json:"postal_code" gorm:"size:32"`
	Country    string `json:"country" gorm:"size:100"`
}

type TopUpInvoice struct {
	TopUpID int `gorm:"primaryKey;autoIncrement:false"`
	TopUpInvoiceDetails
}

func GetTopUpInvoiceDetails(topUpID int) (TopUpInvoiceDetails, bool, error) {
	var invoice TopUpInvoice
	err := DB.First(&invoice, topUpID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return TopUpInvoiceDetails{}, false, nil
	}
	return invoice.TopUpInvoiceDetails, err == nil, err
}

func SaveTopUpInvoiceDetails(topUp *TopUp, details TopUpInvoiceDetails) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var order TopUp
		if err := lockForUpdate(tx).Where("user_id = ?", topUp.UserId).First(&order, topUp.Id).Error; err != nil {
			return err
		}
		if order.Status != common.TopUpStatusSuccess || order.UsesWaffoPancakeInvoice() {
			return ErrTopUpStatusInvalid
		}
		invoice := TopUpInvoice{TopUpID: order.Id, TopUpInvoiceDetails: details}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "top_up_id"}},
			UpdateAll: true,
		}).Create(&invoice).Error
	})
}

func (topUp *TopUp) UsesWaffoPancakeInvoice() bool {
	return topUp.PaymentProvider == PaymentProviderWaffoPancake ||
		(topUp.PaymentProvider == "" && topUp.PaymentMethod == PaymentMethodWaffoPancake)
}

// RecordWaffoPancakeInvoiceURL fills the official link, including on webhook retries.
func RecordWaffoPancakeInvoiceURL(tradeNo, invoiceURL string, subscription bool) error {
	if invoiceURL == "" {
		return nil
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		query := tx.Where("trade_no = ? AND payment_provider = ? AND status = ?", tradeNo, PaymentProviderWaffoPancake, common.TopUpStatusSuccess).
			Where("(invoice_url = '' OR invoice_url IS NULL)").Session(&gorm.Session{})
		if err := query.Model(&TopUp{}).Update("invoice_url", invoiceURL).Error; err != nil {
			return err
		}
		if subscription {
			return query.Model(&SubscriptionOrder{}).Update("invoice_url", invoiceURL).Error
		}
		return nil
	})
}
