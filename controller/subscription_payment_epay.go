package controller

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/go-fuego/fuego"
)

func SubscriptionRequestEpay(c fuego.ContextWithBody[dto.SubscriptionEpayPayRequest]) (*dto.Response[dto.EpayPayResponse], error) {
	if !operation_setting.IsPaymentComplianceConfirmed() {
		return dto.Fail[dto.EpayPayResponse]("Payment, redemption, subscription, and invitation reward features are disabled. The administrator must confirm compliance terms before enabling them.")
	}
	req, err := c.Body()
	if err != nil || req.PlanId <= 0 {
		return dto.Fail[dto.EpayPayResponse]("Invalid parameters")
	}

	plan, err := model.GetSubscriptionPlanById(req.PlanId)
	if err != nil {
		return dto.Fail[dto.EpayPayResponse](err.Error())
	}
	if !plan.Enabled {
		return dto.Fail[dto.EpayPayResponse]("Subscription plan is not enabled")
	}
	if plan.PriceAmount < 0.01 {
		return dto.Fail[dto.EpayPayResponse]("Plan amount is too low")
	}
	if !isEpayMethod(req.PaymentMethod) || !operation_setting.ContainsPayMethod(req.PaymentMethod) {
		return dto.Fail[dto.EpayPayResponse]("Payment method does not exist")
	}

	userId := dto.UserID(c)
	if held, err := model.HasActiveUserSubscriptionForPlan(userId, plan.Id); err != nil {
		return dto.Fail[dto.EpayPayResponse](err.Error())
	} else if held {
		return dto.Fail[dto.EpayPayResponse]("You already hold this plan and it is still active. A plan can be held once at a time; you can add a different plan next to it.")
	}

	if plan.MaxPurchasePerUser > 0 {
		count, err := model.CountUserSubscriptionsByPlan(userId, plan.Id)
		if err != nil {
			return dto.Fail[dto.EpayPayResponse](err.Error())
		}
		if count >= int64(plan.MaxPurchasePerUser) {
			return dto.Fail[dto.EpayPayResponse]("Purchase limit for this plan has been reached")
		}
	}

	callBackAddress := service.GetCallbackAddress()
	returnUrl, err := url.Parse(callBackAddress + "/api/subscription/epay/return")
	if err != nil {
		return dto.Fail[dto.EpayPayResponse]("Callback URL configuration error")
	}
	notifyUrl, err := url.Parse(callBackAddress + "/api/subscription/epay/notify")
	if err != nil {
		return dto.Fail[dto.EpayPayResponse]("Callback URL configuration error")
	}

	tradeNo := fmt.Sprintf("%s%d", common.GetRandomString(6), time.Now().Unix())
	tradeNo = fmt.Sprintf("SUBUSR%dNO%s", userId, tradeNo)

	client := GetEpayClient()
	if client == nil {
		return dto.Fail[dto.EpayPayResponse]("Payment information has not been configured by administrator")
	}

	order := &model.SubscriptionOrder{
		UserId:          userId,
		PlanId:          plan.Id,
		Money:           plan.PriceAmount,
		TradeNo:         tradeNo,
		PaymentMethod:   req.PaymentMethod,
		PaymentProvider: model.PaymentProviderEpay,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	if err := order.Insert(); err != nil {
		return dto.Fail[dto.EpayPayResponse]("Failed to create order")
	}
	uri, params, err := client.Purchase(&epay.PurchaseArgs{
		Type:           req.PaymentMethod,
		ServiceTradeNo: tradeNo,
		Name:           fmt.Sprintf("SUB:%s", plan.Title),
		Money:          strconv.FormatFloat(plan.PriceAmount, 'f', 2, 64),
		Device:         epay.PC,
		NotifyUrl:      notifyUrl,
		ReturnUrl:      returnUrl,
	})
	if err != nil {
		_ = model.ExpireSubscriptionOrder(tradeNo, model.PaymentProviderEpay)
		return dto.Fail[dto.EpayPayResponse]("Failed to start payment")
	}
	return dto.Ok(dto.EpayPayResponse{Params: params, Url: uri})
}

func SubscriptionEpayNotify(c *gin.Context) {
	verified := verifyEpayCallback(c)
	if verified == nil || verified.TradeStatus != epay.StatusTradeSuccess || !completeEpaySubscription(verified) {
		c.String(http.StatusOK, "fail")
		return
	}
	c.String(http.StatusOK, "success")
}

func SubscriptionEpayReturn(c *gin.Context) {
	verified := verifyEpayCallback(c)
	result := "fail"
	if verified != nil {
		if verified.TradeStatus != epay.StatusTradeSuccess {
			result = "pending"
		} else if completeEpaySubscription(verified) {
			result = "success"
		}
	}
	c.Redirect(http.StatusFound, paymentReturnPath(c, "/wallet?pay="+result))
}

func completeEpaySubscription(verified *epay.VerifyRes) bool {
	tradeNo := verified.ServiceTradeNo
	LockOrder(tradeNo)
	defer UnlockOrder(tradeNo)
	order := model.GetSubscriptionOrderByTradeNo(tradeNo)
	if order == nil || order.PaymentProvider != model.PaymentProviderEpay || !paymentMoneyMatches(order.Money, verified.Money) {
		return false
	}
	return model.CompleteSubscriptionOrder(tradeNo, common.GetJsonString(verified), model.PaymentProviderEpay, verified.Type) == nil
}
