package controller

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestEmailLinkMail(t *testing.T) {
	const base = "https://example.com/gateway"
	const secret = "sample_link-01"
	const code = "012345"
	englishSubject, englishBody := emailLinkMail("en", base, secret, code, false)
	for locale, button := range map[string]string{
		"en": "Sign in", "de": "Anmelden", "fr": "Se connecter",
		"it": "Accedi", "es": "Iniciar sesión", "pt-BR": "Entrar",
		"ja": "ログイン", "ko": "로그인", "tr": "Giriş yap",
		"hi": "साइन इन करें", "id": "Masuk", "pl": "Zaloguj się",
		"vi": "Đăng nhập", "zh-CN": "登录", "zh-TW": "登入",
		"ru": "Войти", "ar": "تسجيل الدخول", "he": "כניסה",
	} {
		t.Run(locale, func(t *testing.T) {
			subject, body := emailLinkMail(locale, base, secret, code, false)
			if subject == "" || (locale != "en" && subject == englishSubject) {
				t.Error("missing localized subject")
			}
			for _, want := range []string{
				`href="` + base + "/" + locale + "/auth/email-link#l=" + secret + `"`,
				">" + button + "</a>", ">012345<", "15",
			} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q", want)
				}
			}
		})
	}
	for _, locale := range []string{"", "../unknown", "en/other"} {
		subject, body := emailLinkMail(locale, base, secret, code, false)
		if subject != englishSubject || body != englishBody {
			t.Errorf("expected English fallback for %q", locale)
		}
	}
}

func TestEmailLinkMailEscaping(t *testing.T) {
	_, body := emailLinkMail("en", "https://example.com", `a&b"#`, "<b>&", false)
	if !strings.Contains(body, `#l=a%26b%22%23"`) || !strings.Contains(body, "&lt;b&gt;&amp;") {
		t.Error("expected a URL-encoded fragment value and HTML-escaped code")
	}
}

func TestEmailLinkSignupBonus(t *testing.T) {
	old, unit := common.QuotaForNewUser, common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaForNewUser, common.QuotaPerUnit = old, unit })
	common.QuotaPerUnit = 500000
	for locale := range emailLinkTexts {
		common.QuotaForNewUser = 25000
		subject, body := emailLinkMail(locale, "", "", "", true)
		require.Contains(t, subject, "$0.05")
		require.Contains(t, body, "$0.05")
		existing, original := emailLinkMail(locale, "", "", "", false)
		require.Equal(t, emailLinkTexts[locale].Subject, existing)
		require.NotContains(t, original, "$0.05")
		common.QuotaForNewUser = 0
		subject, body = emailLinkMail(locale, "", "", "", true)
		require.Equal(t, existing, subject)
		require.Equal(t, original, body)
	}
}
