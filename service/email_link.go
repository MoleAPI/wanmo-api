package service

import (
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

var ErrEmailLinkAttempts = errors.New("Too many incorrect codes. Request a new login email.")

type emailLinkState struct {
	Email       string
	UserID      int
	AuthVersion int64
	IPHash      string
	LinkHash    string
	CodeHash    string
	Attempts    int
	AffCode     string
	InviterID   int
	Attribution *dto.AttributionPayload
}

func EmailLinkEnabled() bool {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return common.EmailLinkLoginEnabled
}

func registrationOpen() bool {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return common.RegisterEnabled
}

// PrepareEmailLink runs off the request path. Undeliverable flows have no usable verifier.
func PrepareEmailLink(token string, req dto.EmailLinkRequest, ipHash string, allowSignup bool) (string, string, error) {
	if !EmailLinkEnabled() {
		return "", "", model.ErrAuthFlowInvalid
	}
	state := emailLinkState{Email: req.Email}
	user, err := model.GetUniqueUserByEmail(req.Email)
	switch {
	case err == nil:
		if user.Role != common.RoleCommonUser || user.Status != common.UserStatusEnabled {
			return "", "", model.ErrAuthFlowInvalid
		}
		state.UserID, state.AuthVersion = user.Id, user.AuthVersion
	case errors.Is(err, model.ErrEmailNotFound) && allowSignup && registrationOpen():
		state.IPHash, state.AffCode, state.Attribution = ipHash, req.AffCode, req.Attribution
		state.InviterID, _ = model.GetUserIdByAffCode(req.AffCode)
	default:
		return "", "", err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", "", err
	}
	number, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", "", err
	}
	link, code := base64.RawURLEncoding.EncodeToString(secret[:]), fmt.Sprintf("%06d", number.Int64())
	state.LinkHash = common.GenerateHMAC("email-link:" + token + ":" + link)
	state.CodeHash = common.GenerateHMAC("email-code:" + token + ":" + code)
	payload, err := common.Marshal(state)
	if err != nil {
		return "", "", err
	}
	ok, err := model.UpdateAuthFlowPayload(token, model.AuthFlowMatch{Purpose: model.AuthFlowPurposeEmailLink}, "{}", string(payload))
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", model.ErrAuthFlowInvalid
	}
	return link, code, nil
}

type EmailLinkResult struct {
	User      model.User
	Bundle    *AuthBundle
	Challenge *LoginChallenge
}

func CompleteEmailLink(req dto.EmailLinkVerifyRequest, ip, userAgent string) (*EmailLinkResult, error) {
	if (req.Code == "") == (req.LinkSecret == "") {
		return nil, model.ErrAuthFlowInvalid
	}
	var result EmailLinkResult
	var state emailLinkState
	var rejected error
	match := model.AuthFlowMatch{Purpose: model.AuthFlowPurposeEmailLink}
	// Claim before comparing either secret. Only the first four failures reopen the row.
	_, err := model.ConsumeAuthFlowWithAction(req.FlowToken, match, func(tx *gorm.DB, flow *model.AuthFlow) error {
		if common.UnmarshalJsonStr(flow.Payload, &state) != nil || !EmailLinkEnabled() {
			return model.ErrAuthFlowInvalid
		}
		actual, expected := common.GenerateHMAC("email-code:"+req.FlowToken+":"+req.Code), state.CodeHash
		if req.LinkSecret != "" {
			actual, expected = common.GenerateHMAC("email-link:"+req.FlowToken+":"+req.LinkSecret), state.LinkHash
		}
		if !hmac.Equal([]byte(actual), []byte(expected)) {
			state.Attempts++
			if state.Attempts >= 5 {
				rejected = ErrEmailLinkAttempts
				return nil
			}
			rejected = model.ErrAuthFlowInvalid
			body, err := common.Marshal(state)
			if err != nil {
				return err
			}
			return tx.Model(flow).Updates(map[string]any{"payload": string(body), "consumed_at": nil}).Error
		}
		user := &result.User
		if state.UserID == 0 {
			if !registrationOpen() {
				rejected = model.ErrAuthFlowInvalid
				return nil
			}
			prefix, _, _ := strings.Cut(state.Email, "@")
			prefix = strings.Map(func(r rune) rune {
				if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
					return r
				}
				return -1
			}, prefix)
			name := prefix[:min(10, len(prefix))] + "_" + common.GetRandomString(9)
			*user = model.User{Username: name, DisplayName: name, Email: state.Email, Role: common.RoleCommonUser, RegisterIpHash: state.IPHash}
			if err := user.InsertWithTx(tx, state.InviterID); err != nil {
				return err
			}
		} else {
			user.Id = state.UserID
		}
		current, err := model.LockUserVerificationState(tx, user.Id)
		if err != nil {
			return err
		}
		if current.Status != common.UserStatusEnabled || current.Role != common.RoleCommonUser || (state.UserID != 0 && state.AuthVersion != current.AuthVersion) {
			return model.ErrAuthFlowInvalid
		}
		if err := tx.Omit("password", "access_token").First(user, user.Id).Error; err != nil {
			return err
		}
		if model.NormalizeEmail(user.Email) != state.Email {
			return model.ErrAuthFlowInvalid
		}
		result.Challenge, err = startLoginChallenge(tx, current, model.AuthFlowPurposeEmailLink, nil)
		if err != nil || result.Challenge != nil {
			return err
		}
		session, refresh, err := newLoginSession(user.Id, current.AuthVersion, model.AuthFlowPurposeEmailLink, ip, userAgent)
		if err != nil {
			return err
		}
		if err := model.CreateLimitedSessionWithTx(tx, session); err != nil {
			return err
		}
		result.Bundle, err = issueAuthBundle(session, session.SID+"."+refresh, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	if rejected != nil {
		return nil, rejected
	}
	if state.UserID == 0 {
		result.User.FinishInsert(state.InviterID)
		if err := model.RecordUserAttribution(result.User.Id, "email_link", state.AffCode, state.InviterID, state.Attribution); err != nil {
			common.SysLog("Could not record email login attribution")
		}
	}
	return &result, nil
}
