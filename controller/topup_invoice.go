package controller

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"math"
	"mime"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/go-opentype/fonts/notosanssc"
	"github.com/go-pdf/fpdf"
	"gorm.io/gorm"
)

type topUpInvoiceView struct {
	NeedInvoice            bool                      `json:"need_invoice"`
	InvoiceFeeRate         float64                   `json:"invoice_fee_rate"`
	PartnerInvoiceEligible bool                      `json:"partner_invoice_eligible"`
	InvoiceStatus          string                    `json:"invoice_status"`
	SystemName             string                    `json:"system_name"`
	InvoiceNo              string                    `json:"invoice_no"`
	InvoiceURL             string                    `json:"invoice_url,omitempty"`
	Details                model.TopUpInvoiceDetails `json:"invoice_details"`
	CustomerName           string                    `json:"customer_name"`
	CustomerEmail          string                    `json:"customer_email"`
	CustomerCompany        string                    `json:"customer_company"`
	CustomerTaxID          string                    `json:"customer_tax_id"`
	CustomerAddress        string                    `json:"customer_address"`
	TradeNo                string                    `json:"trade_no"`
	GatewayTradeNo         string                    `json:"gateway_trade_no"`
	PaymentMethod          string                    `json:"payment_method"`
	PaymentProvider        string                    `json:"payment_provider"`
	TopUpAmount            string                    `json:"top_up_amount"`
	CreditedQuota          string                    `json:"credited_quota"`
	PaidAmount             string                    `json:"paid_amount"`
	CreatedAt              string                    `json:"created_at"`
	CompletedAt            string                    `json:"completed_at"`
	IssuedAt               string                    `json:"issued_at"`
	CanEdit                bool                      `json:"can_edit"`
}

var topUpReceiptHTML = template.Must(template.New("payment-receipt").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Payment Receipt {{.InvoiceNo}}</title>
<style>
  body { font: 1rem/1.5 system-ui, sans-serif; color: #182230; margin: 2rem auto; max-width: 46rem; padding: 0 1rem; }
  h1 { margin: 0 0 1rem; }
  dt { font-weight: 600; margin-top: .75rem; }
  dd { margin: 0; overflow-wrap: anywhere; }
</style>
<main>
  <h1>Payment Receipt</h1>
  <dl>{{range .Fields}}{{if index . 1}}<dt>{{index . 0}}</dt><dd>{{index . 1}}</dd>{{end}}{{end}}</dl>
</main>
</html>`))

func paidTopUpForInvoice(c *gin.Context) *model.TopUp {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("Invalid order ID"))
		return nil
	}
	if c.GetInt("id") <= 0 {
		common.ApiErrorStatus(c, http.StatusUnauthorized, errors.New("Unauthorized"))
		return nil
	}
	var order model.TopUp
	if err := model.DB.WithContext(c.Request.Context()).First(&order, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.ApiErrorStatus(c, http.StatusNotFound, errors.New("Top-up order not found"))
		} else {
			common.ApiErrorStatus(c, http.StatusInternalServerError, errors.New("Unable to load receipt"))
		}
		return nil
	}
	if order.UserId != c.GetInt("id") && c.GetInt("role") < common.RoleAdminUser {
		common.ApiErrorStatus(c, http.StatusForbidden, errors.New("Access to this receipt is forbidden"))
		return nil
	}
	if order.Status != common.TopUpStatusSuccess {
		common.ApiErrorStatus(c, http.StatusConflict, errors.New("Only completed orders have receipts"))
		return nil
	}
	c.Header("Cache-Control", "private, no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	return &order
}

func GetTopUpInvoice(c *gin.Context) {
	order := paidTopUpForInvoice(c)
	if order == nil {
		return
	}
	asJSON := c.Query("format") == "json"
	view := newTopUpInvoiceView(order)
	if order.UsesWaffoPancakeInvoice() {
		view.InvoiceURL = service.WaffoPancakeInvoiceURL(order.InvoiceUrl)
		if view.InvoiceURL == "" {
			common.ApiErrorStatus(c, http.StatusConflict, errors.New("The Waffo Pancake invoice is unavailable"))
			return
		}
		auditTopUpInvoice(c, order, "topup.invoice_view")
		if asJSON {
			common.ApiSuccess(c, view)
		} else {
			c.Redirect(http.StatusFound, view.InvoiceURL)
		}
		return
	}

	details, saved, err := model.GetTopUpInvoiceDetails(order.Id)
	if err != nil {
		common.ApiErrorStatus(c, http.StatusInternalServerError, errors.New("Unable to load receipt"))
		return
	}
	if !saved {
		var owner model.User
		err := model.DB.WithContext(c.Request.Context()).Select("display_name", "username", "email").First(&owner, order.UserId).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			common.ApiErrorStatus(c, http.StatusInternalServerError, errors.New("Unable to load receipt"))
			return
		}
		details.Name = strings.TrimSpace(owner.DisplayName)
		if details.Name == "" {
			details.Name = owner.Username
		}
		if details.Name == "" {
			details.Name = fmt.Sprintf("User #%d", order.UserId)
		}
		details.Email = owner.Email
	}
	view.Details = details
	view.CustomerName = details.Name
	view.CustomerEmail = details.Email
	view.CustomerCompany = details.Company
	view.CustomerTaxID = details.TaxID
	view.CustomerAddress = topUpInvoiceAddress(details)
	view.CanEdit = !c.GetBool("use_access_token")
	if asJSON {
		auditTopUpInvoice(c, order, "topup.invoice_view")
		common.ApiSuccess(c, view)
		return
	}

	var body bytes.Buffer
	asPDF := c.Query("download") == "1" || c.Query("format") == "pdf"
	if asPDF {
		err = renderTopUpReceiptPDF(&body, view)
	} else {
		err = topUpReceiptHTML.Execute(&body, view)
	}
	if err != nil {
		common.ApiErrorStatus(c, http.StatusInternalServerError, errors.New("Unable to render receipt"))
		return
	}
	auditTopUpInvoice(c, order, "topup.invoice_view")
	if asPDF {
		c.Header("Content-Disposition", `attachment; filename="receipt-`+view.InvoiceNo+`.pdf"`)
		c.Data(http.StatusOK, "application/pdf", body.Bytes())
		return
	}
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'none'; sandbox")
	c.Data(http.StatusOK, "text/html; charset=utf-8", body.Bytes())
}

func UpdateTopUpInvoice(c *gin.Context) {
	order := paidTopUpForInvoice(c)
	if order == nil {
		return
	}
	if order.UsesWaffoPancakeInvoice() {
		common.ApiErrorStatus(c, http.StatusConflict, errors.New("Waffo Pancake orders use the official provider invoice"))
		return
	}
	contentType, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if contentType != "application/json" {
		common.ApiErrorStatus(c, http.StatusUnsupportedMediaType, errors.New("Expected a JSON request"))
		return
	}
	var details *model.TopUpInvoiceDetails
	body := http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if err := common.DecodeJsonBody(body, &details); err != nil || details == nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("Invalid receipt information"))
		return
	}
	if err := normalizeTopUpInvoiceDetails(details); err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, err)
		return
	}
	if err := model.SaveTopUpInvoiceDetails(order, *details); err != nil {
		if errors.Is(err, model.ErrTopUpStatusInvalid) || errors.Is(err, gorm.ErrRecordNotFound) {
			common.ApiErrorStatus(c, http.StatusConflict, errors.New("The order no longer supports editing its receipt"))
		} else {
			common.ApiErrorStatus(c, http.StatusInternalServerError, errors.New("Unable to save receipt information"))
		}
		return
	}
	auditTopUpInvoice(c, order, "topup.invoice_update")
	common.ApiSuccess(c, nil)
}

func auditTopUpInvoice(c *gin.Context, order *model.TopUp, action string) {
	if order.UserId != c.GetInt("id") {
		recordManageAuditFor(c, order.UserId, action, map[string]any{"topup_id": order.Id})
	}
}

func normalizeTopUpInvoiceDetails(details *model.TopUpInvoiceDetails) error {
	fields := []struct {
		value *string
		limit int
	}{
		{&details.Name, 120}, {&details.Email, 254}, {&details.Company, 160},
		{&details.TaxID, 80}, {&details.Address, 240}, {&details.City, 100},
		{&details.State, 100}, {&details.PostalCode, 32}, {&details.Country, 100},
	}
	for _, field := range fields {
		*field.value = strings.TrimSpace(*field.value)
		if utf8.RuneCountInString(*field.value) > field.limit || strings.ContainsFunc(*field.value, unicode.IsControl) {
			return errors.New("A receipt field is too long or contains unsupported characters")
		}
	}
	if details.Email != "" {
		email, err := mail.ParseAddress(details.Email)
		if err != nil || email.Address != details.Email {
			return errors.New("Invalid receipt email address")
		}
	}
	return nil
}

func topUpInvoiceAddress(details model.TopUpInvoiceDetails) string {
	parts := []string{details.Address, details.City, details.State, details.PostalCode, details.Country}
	var address []string
	for _, part := range parts {
		if part != "" {
			address = append(address, part)
		}
	}
	return strings.Join(address, ", ")
}

func newTopUpInvoiceView(order *model.TopUp) topUpInvoiceView {
	paid := order.PaidAmount
	// NowPayments reports PaidAmount in crypto, while CheckoutCurrency is the quote currency.
	if paid <= 0 || order.PaymentProvider == model.PaymentProviderNowPayments || order.PaymentMethod == model.PaymentMethodNowPayments {
		paid = max(order.Money, order.ChargedMoney)
	}
	paidAmount := "-"
	if paid > 0 && !math.IsInf(paid, 0) {
		paidAmount = strings.TrimSpace(strings.ToUpper(order.CheckoutCurrency) + " " + strconv.FormatFloat(paid, 'f', -1, 64))
	}
	invoiceStatus := "receipt"
	partner := order.PaymentProvider == model.PaymentProviderEpay || order.PaymentProvider == model.PaymentProviderLanTu
	if partner {
		invoiceStatus = "not_requested_non_retroactive"
		if order.NeedInvoice {
			invoiceStatus = "requested"
		}
	}
	return topUpInvoiceView{
		NeedInvoice:            order.NeedInvoice,
		InvoiceFeeRate:         order.InvoiceFeeRate,
		PartnerInvoiceEligible: partner && order.NeedInvoice,
		InvoiceStatus:          invoiceStatus,
		SystemName:             common.SystemName,
		InvoiceNo:              fmt.Sprintf("REC-%d", order.Id),
		TradeNo:                order.TradeNo,
		GatewayTradeNo:         order.ProviderPaymentId,
		PaymentMethod:          order.PaymentMethod,
		PaymentProvider:        order.PaymentProvider,
		TopUpAmount:            strconv.FormatInt(order.Amount, 10),
		CreditedQuota:          strconv.FormatInt(order.CreditedQuota, 10),
		PaidAmount:             paidAmount,
		CreatedAt:              topUpInvoiceTime(order.CreateTime),
		CompletedAt:            topUpInvoiceTime(order.CompleteTime),
		IssuedAt:               topUpInvoiceTime(order.CompleteTime),
	}
}

func topUpInvoiceTime(timestamp int64) string {
	if timestamp <= 0 {
		return ""
	}
	return time.Unix(timestamp, 0).UTC().Format(time.RFC3339)
}

func (view topUpInvoiceView) Fields() [][2]string {
	return [][2]string{
		{"Merchant", view.SystemName}, {"Receipt No.", view.InvoiceNo}, {"Completed At", view.CompletedAt},
		{"Customer", view.CustomerName}, {"Email", view.CustomerEmail}, {"Company", view.CustomerCompany},
		{"Tax / VAT ID", view.CustomerTaxID}, {"Billing Address", view.CustomerAddress},
		{"Order No.", view.TradeNo}, {"Gateway Order No.", view.GatewayTradeNo},
		{"Payment Provider", view.PaymentProvider}, {"Payment Method", view.PaymentMethod},
		{"Invoice Status", view.InvoiceStatus}, {"Top-up Amount", view.TopUpAmount}, {"Credited Quota", view.CreditedQuota}, {"Paid Amount", view.PaidAmount},
	}
}

func renderTopUpReceiptPDF(body *bytes.Buffer, view topUpInvoiceView) error {
	const margin = 18.0
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetTitle("Payment Receipt "+view.InvoiceNo, false)
	pdf.SetMargins(margin, margin, margin)
	pdf.SetAutoPageBreak(true, margin)
	pdf.AddUTF8FontFromBytes("NotoSansSC", "", notosanssc.TTF)
	pdf.AddPage()
	pdf.SetFont("NotoSansSC", "", 20)
	pdf.CellFormat(0, 14, "Payment Receipt", "", 1, "L", false, 0, "")
	pdf.SetFont("NotoSansSC", "", 10)
	pageWidth, _ := pdf.GetPageSize()
	maxWidth := pageWidth - 2*(margin+pdf.GetCellMargin())
	for _, field := range view.Fields() {
		if field[1] == "" {
			continue
		}
		runes := []rune(field[0] + ": " + field[1])
		start, width := 0, 0.0
		// fpdf's automatic wrapping drops a Chinese character at the line break.
		for i, r := range runes {
			// shortcut: fpdf only encodes BMP characters, switch renderers if supplementary glyphs are required.
			switch {
			case unicode.IsControl(r):
				runes[i] = ' '
			case r > 0xffff:
				runes[i] = unicode.ReplacementChar
			}
			glyphWidth := pdf.GetStringWidth(string(runes[i]))
			if width+glyphWidth > maxWidth && i > start {
				pdf.CellFormat(0, 6, string(runes[start:i]), "", 1, "L", false, 0, "")
				start, width = i, 0
			}
			width += glyphWidth
		}
		pdf.CellFormat(0, 6, string(runes[start:]), "", 1, "L", false, 0, "")
	}
	return pdf.Output(body)
}
