package model

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"gorm.io/gorm"
)

type EmailSignup struct {
	Email       string
	IPHash      string
	AffCode     string
	InviterID   int
	Attribution *dto.AttributionPayload
	Terms       *TermsShown `json:"terms,omitempty"`
}

func NewEmailSignup(req dto.EmailLinkRequest, ipHash string) EmailSignup {
	state := EmailSignup{Email: req.Email}
	state.IPHash, state.AffCode, state.Attribution = ipHash, req.AffCode, req.Attribution
	state.InviterID, _ = GetUserIdByAffCode(req.AffCode)
	terms := TermsShown{Version: strings.TrimSpace(req.TermsVersion), Locale: strings.TrimSpace(req.TermsLocale), Text: strings.TrimSpace(req.TermsText)}
	if terms.Valid() {
		state.Terms = &terms
	}
	return state
}

func (state EmailSignup) Insert(tx *gorm.DB, user *User) error {
	prefix, _, _ := strings.Cut(state.Email, "@")
	prefix = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, prefix)
	name := prefix[:min(10, len(prefix))] + "_" + common.GetRandomString(9)
	*user = User{Username: name, DisplayName: name, Email: state.Email, Role: common.RoleCommonUser, RegisterIpHash: state.IPHash}
	if err := user.InsertWithTx(tx, state.InviterID); err != nil {
		return err
	}
	if state.Terms != nil {
		if err := RecordTermsAcceptanceWithTx(tx, user.Id, TermsSourceRegister, *state.Terms); err != nil {
			return err
		}
	}
	return nil
}

func (state EmailSignup) Finish(user *User) {
	user.FinishInsert(state.InviterID)
	if err := RecordUserAttribution(user.Id, "email_link", state.AffCode, state.InviterID, state.Attribution); err != nil {
		common.SysLog("Could not record email login attribution")
	}
}
