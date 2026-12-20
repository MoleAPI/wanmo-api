package controller

import (
	"fmt"
	"html/template"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

type emailLinkText struct {
	Subject, Button, Instructions, Expiry, Ignore, Bonus string
}

var emailLinkTexts = map[string]emailLinkText{
	"en": {
		"Your sign-in link", "Sign in",
		"Or enter this six-digit code on the page where you requested it:",
		"The link and code expire in 15 minutes.",
		"If you didn’t request this email, you can ignore it.",
		"%s in sign-up credit",
	},
	"de": {
		"Dein Anmeldelink", "Anmelden",
		"Oder gib diesen sechsstelligen Code auf der Seite ein, auf der du ihn angefordert hast:",
		"Der Link und der Code sind 15 Minuten gültig.",
		"Falls du diese E-Mail nicht angefordert hast, kannst du sie ignorieren.",
		"%s Startguthaben",
	},
	"fr": {
		"Votre lien de connexion", "Se connecter",
		"Vous pouvez aussi saisir ce code à six chiffres sur la page où vous l’avez demandé :",
		"Le lien et le code expirent dans 15 minutes.",
		"Si vous n’avez pas demandé cet e-mail, vous pouvez l’ignorer.",
		"%s de crédit à l’inscription",
	},
	"it": {
		"Il tuo link di accesso", "Accedi",
		"Oppure inserisci questo codice a sei cifre nella pagina in cui lo hai richiesto:",
		"Il link e il codice scadono tra 15 minuti.",
		"Se non hai richiesto questa email, puoi ignorarla.",
		"%s di credito alla registrazione",
	},
	"es": {
		"Tu enlace de acceso", "Iniciar sesión",
		"También puedes introducir este código de seis dígitos en la página donde lo solicitaste:",
		"El enlace y el código caducan en 15 minutos.",
		"Si no solicitaste este correo, puedes ignorarlo.",
		"%s de saldo al registrarte",
	},
	"pt-BR": {
		"Seu link de acesso", "Entrar",
		"Ou digite este código de seis dígitos na página em que você o solicitou:",
		"O link e o código expiram em 15 minutos.",
		"Se você não solicitou este e-mail, pode ignorá-lo.",
		"%s de crédito ao se cadastrar",
	},
	"ja": {
		"ログイン用リンクのお知らせ", "ログイン",
		"または、ログインをリクエストしたページで次の6桁のコードを入力してください。",
		"リンクとコードの有効期限は15分です。",
		"このメールに心当たりがない場合は、無視してください。",
		"新規登録で %s 分のクレジットを付与",
	},
	"ko": {
		"로그인 링크 안내", "로그인",
		"또는 로그인을 요청한 페이지에 다음 6자리 코드를 입력하세요.",
		"링크와 코드는 15분 후에 만료됩니다.",
		"직접 요청하지 않았다면 이 이메일을 무시하세요.",
		"가입 시 %s 크레딧 지급",
	},
	"tr": {
		"Giriş bağlantınız", "Giriş yap",
		"İsterseniz bu altı haneli kodu giriş isteğinde bulunduğunuz sayfaya girin:",
		"Bağlantı ve kod 15 dakika sonra geçerliliğini yitirir.",
		"Bu e-postayı siz istemediyseniz dikkate almayın.",
		"Kayıt hediyesi %s kredi",
	},
	"hi": {
		"आपका साइन इन लिंक", "साइन इन करें",
		"या जिस पेज से आपने कोड माँगा था, उस पर यह छह अंकों का कोड डालें:",
		"लिंक और कोड 15 मिनट बाद काम करना बंद कर देंगे।",
		"अगर आपने यह ईमेल नहीं माँगा था, तो इसे अनदेखा करें।",
		"साइन अप करने पर %s क्रेडिट",
	},
	"id": {
		"Tautan masuk Anda", "Masuk",
		"Atau masukkan kode enam digit ini di halaman tempat Anda memintanya:",
		"Tautan dan kode akan kedaluwarsa dalam 15 menit.",
		"Jika Anda tidak meminta email ini, abaikan saja.",
		"Kredit pendaftaran %s",
	},
	"pl": {
		"Twój link do logowania", "Zaloguj się",
		"Możesz też wpisać ten sześciocyfrowy kod na stronie, z której wysłano prośbę o logowanie:",
		"Link i kod wygasną za 15 minut.",
		"Jeśli to nie Ty prosisz o zalogowanie, zignoruj tę wiadomość.",
		"%s na start po rejestracji",
	},
	"vi": {
		"Liên kết đăng nhập của bạn", "Đăng nhập",
		"Hoặc nhập mã gồm sáu chữ số này trên trang bạn đã dùng để yêu cầu đăng nhập:",
		"Liên kết và mã sẽ hết hạn sau 15 phút.",
		"Nếu bạn không yêu cầu email này, hãy bỏ qua email.",
		"Tặng %s khi đăng ký",
	},
	"zh-CN": {
		"你的登录链接", "登录",
		"你也可以在发起登录的页面输入以下六位验证码：",
		"链接和验证码将在 15 分钟后失效。",
		"如果不是你本人发起的登录，请忽略这封邮件。",
		"注册即送 %s 额度",
	},
	"zh-TW": {
		"你的登入連結", "登入",
		"你也可以在原本的登入頁面輸入以下六位數驗證碼：",
		"連結和驗證碼將在 15 分鐘後失效。",
		"如果你沒有要求登入，請忽略這封郵件。",
		"註冊即贈 %s 額度",
	},
	"ru": {
		"Ваша ссылка для входа", "Войти",
		"Или введите этот шестизначный код на странице, где вы его запросили:",
		"Ссылка и код действительны 15 минут.",
		"Если вы не запрашивали это письмо, проигнорируйте его.",
		"Бонус за регистрацию %s",
	},
	"ar": {
		"رابط تسجيل الدخول الخاص بك", "تسجيل الدخول",
		"أو أدخل هذا الرمز المكوّن من ستة أرقام في الصفحة التي طلبته منها:",
		"تنتهي صلاحية الرابط والرمز بعد 15 دقيقة.",
		"إذا لم تطلب هذه الرسالة، فتجاهلها.",
		"رصيد بقيمة %s عند التسجيل",
	},
	"he": {
		"קישור הכניסה שלך", "כניסה",
		"אפשר גם להזין את הקוד הבא בן שש הספרות בדף שבו ביקשת אותו:",
		"תוקף הקישור והקוד יפוג בעוד 15 דקות.",
		"אם לא ביקשת את ההודעה הזו, אפשר להתעלם ממנה.",
		"קרדיט בסך %s בהרשמה",
	},
}

var emailLinkTemplate = template.Must(template.New("email-link").Parse(`<div lang="{{.Locale}}" dir="{{.Dir}}">
{{if .Bonus}}<p>{{.Bonus}}</p>{{end}}<p><a href="{{.Base}}/{{.Locale}}/{{if .Secret}}auth/email-link#l={{.Secret}}{{else}}login{{end}}" style="display:inline-block;padding:12px 24px;background:#174ea6;color:#fff;border-radius:6px;text-decoration:none">{{.Button}}</a></p>
{{if .Code}}<p>{{.Instructions}}</p>
<p><strong dir="ltr">{{.Code}}</strong></p>
<p>{{.Expiry}}</p>
<p>{{.Ignore}}</p>{{end}}
</div>`))

func emailLinkMail(locale, base, secret, code string, signup bool) (subject, html string) {
	text, ok := emailLinkTexts[locale]
	if !ok {
		locale = "en"
		text = emailLinkTexts[locale]
	}
	common.OptionMapRWMutex.RLock()
	quota, unit := common.QuotaForNewUser, common.QuotaPerUnit
	common.OptionMapRWMutex.RUnlock()
	if signup && quota > 0 && unit > 0 {
		credit := float64(quota) / unit
		amount := strconv.FormatFloat(credit, 'f', -1, 64)
		if _, fraction, _ := strings.Cut(amount, "."); len(fraction) < 2 {
			amount = fmt.Sprintf("%.2f", credit)
		}
		text.Bonus = fmt.Sprintf(text.Bonus, "$"+amount)
		text.Subject += " · " + text.Bonus
	} else {
		text.Bonus = ""
	}
	return renderEmailLink(text, locale, base, secret, code)
}

func renderEmailLink(text emailLinkText, locale, base, secret, code string) (string, string) {
	dir := "ltr"
	if locale == "ar" || locale == "he" {
		dir = "rtl"
	}
	var body strings.Builder
	if err := emailLinkTemplate.Execute(&body, struct {
		emailLinkText
		Locale, Dir, Base, Secret, Code string
	}{text, locale, dir, base, secret, code}); err != nil {
		return "", ""
	}
	return text.Subject, body.String()
}

func guestTopUpMail(locale, base string) (string, string) {
	subject := map[string]string{
		"en":    "Your account is ready and your top-up has been credited.",
		"zh-CN": "账号已创建，充值已到账。",
		"zh-TW": "帳號已建立，儲值已到帳。",
		"de":    "Ihr Konto wurde erstellt und die Aufladung gutgeschrieben.",
		"fr":    "Votre compte est créé et votre recharge a été créditée.",
		"it":    "Account creato e ricarica accreditata.",
		"es":    "Tu cuenta se ha creado y la recarga se ha abonado.",
		"pt-BR": "Sua conta foi criada e a recarga foi creditada.",
		"ja":    "アカウントが作成され、チャージが反映されました。",
		"ko":    "계정이 생성되었으며 충전 금액이 반영되었습니다.",
		"tr":    "Hesabınız oluşturuldu ve bakiye yüklendi.",
		"hi":    "आपका खाता बन गया है और रिचार्ज की राशि जमा हो गई है।",
		"id":    "Akun Anda telah dibuat dan saldo telah ditambahkan.",
		"pl":    "Konto zostało utworzone, a saldo doładowane.",
		"vi":    "Tài khoản đã được tạo và số tiền nạp đã được ghi có.",
		"ru":    "Аккаунт создан, средства зачислены.",
		"ar":    "تم إنشاء حسابك وإضافة الرصيد.",
		"he":    "החשבון נוצר והיתרה נטענה.",
	}
	if subject[locale] == "" {
		locale = "en"
	}
	text := emailLinkTexts[locale]
	text.Subject = subject[locale]
	text.Bonus = text.Subject
	return renderEmailLink(text, locale, base, "", "")
}
