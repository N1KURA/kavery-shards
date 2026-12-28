// Package playintegrity — опциональная серверная верификация Play
// Integrity (ТЗ «закрыть читерство» п.2.4): если заданы
// PLAY_INTEGRITY_PROJECT_ID + PLAY_INTEGRITY_SA_JSON (сервисный аккаунт),
// клиент обязан прислать integrity-токен, сервер требует
// MEETS_DEVICE_INTEGRITY. Без GCP-ключей проверка отключена (MVP не
// блокируется), но TEE-аттестация обязательна всегда.
package playintegrity

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Endpoints Google (переопределяются в тестах через WithTokenURL/WithDecodeURL).
const (
	TokenURL  = "https://oauth2.googleapis.com/token"
	DecodeURL = "https://playintegrity.googleapis.com/v1/%s:decode"
)

// serviceAccount — минимальный набор полей ключа сервисного аккаунта.
type serviceAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
}

// Verdict — разбор ответа decode (нужные поля).
type Verdict struct {
	RequestDetails struct {
		RequestPackageName string `json:"requestPackageName"`
		TimestampMillis    string `json:"timestampMillis"`
	} `json:"requestDetails"`
	AppIntegrity struct {
		DeviceIntegrity []string `json:"deviceIntegrity"`
	} `json:"appIntegrity"`
}

// Verifier — проверка integrity-токена.
type Verifier struct {
	projectID  string
	pkg        string
	sa         serviceAccount
	tokenURL   string
	decodeURL  string
	httpClient *http.Client
}

// New — saJSON: содержимое JSON-ключа сервисного аккаунта (или путь к файлу
// начиная с "/"). pkg — ожидаемый applicationId APK.
func New(projectID, saJSON, pkg string) (*Verifier, error) {
	sa, err := parseSA(saJSON)
	if err != nil {
		return nil, err
	}
	if projectID == "" || pkg == "" {
		return nil, errors.New("playintegrity: PLAY_INTEGRITY_PROJECT_ID и пакет обязательны")
	}
	return &Verifier{
		projectID:  projectID,
		pkg:        pkg,
		sa:         sa,
		tokenURL:   TokenURL,
		decodeURL:  DecodeURL,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}, nil
}

// WithTokenURL / WithDecodeURL / WithHTTPClient — тестовые переопределения.
func (v *Verifier) WithTokenURL(u string) *Verifier { v.tokenURL = u; return v }

func (v *Verifier) WithDecodeURL(base string) *Verifier {
	v.decodeURL = base + "/v1/%s:decode"
	return v
}

func (v *Verifier) WithHTTPClient(c *http.Client) *Verifier { v.httpClient = c; return v }

// parseSA — инлайн-JSON или путь к файлу.
func parseSA(saJSON string) (serviceAccount, error) {
	var sa serviceAccount
	if saJSON == "" {
		return sa, errors.New("playintegrity: PLAY_INTEGRITY_SA_JSON не задан")
	}
	if strings.HasPrefix(saJSON, "/") || strings.HasPrefix(saJSON, "./") {
		b, err := os.ReadFile(saJSON)
		if err != nil {
			return sa, fmt.Errorf("playintegrity: файл ключа: %w", err)
		}
		saJSON = string(b)
	}
	if err := json.Unmarshal([]byte(saJSON), &sa); err != nil {
		return sa, fmt.Errorf("playintegrity: SA JSON: %w", err)
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return sa, errors.New("playintegrity: в SA JSON нет client_email/private_key")
	}
	return sa, nil
}

// Verify — полный ход: access-токен по SA JWT → decode integrity-токена →
// requestPackageName совпадает + MEETS_DEVICE_INTEGRITY.
func (v *Verifier) Verify(integrityToken string) error {
	if strings.TrimSpace(integrityToken) == "" {
		return errors.New("play_integrity_token отсутствует")
	}
	access, err := v.accessToken()
	if err != nil {
		return fmt.Errorf("google auth: %w", err)
	}
	verdict, err := v.decode(access, integrityToken)
	if err != nil {
		return err
	}
	if verdict.RequestDetails.RequestPackageName != v.pkg {
		return fmt.Errorf("playintegrity: пакет %q не совпадает", verdict.RequestDetails.RequestPackageName)
	}
	meets := false
	for _, d := range verdict.AppIntegrity.DeviceIntegrity {
		if d == "MEETS_DEVICE_INTEGRITY" {
			meets = true
			break
		}
	}
	if !meets {
		return errors.New("playintegrity: нет MEETS_DEVICE_INTEGRITY")
	}
	return nil
}

// accessToken — JWT-bearer обмен по service account (RS256).
func (v *Verifier) accessToken() (string, error) {
	priv, err := parseRSAKey(v.sa.PrivateKey)
	if err != nil {
		return "", err
	}
	now := time.Now()
	header := base64URLEncode([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims := fmt.Sprintf(`{"iss":%q,"scope":"https://www.googleapis.com/auth/playintegrity","aud":%q,"iat":%d,"exp":%d}`,
		v.sa.ClientEmail, TokenURL, now.Unix(), now.Add(time.Hour).Unix())
	payload := base64URLEncode([]byte(claims))
	signing := header + "." + payload
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	jwt := signing + "." + base64URLEncode(sig)

	form := url.Values{"assertion": {jwt}, "grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}}
	resp, err := v.httpClient.PostForm(v.tokenURL, form)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("token endpoint: %s", strings.TrimSpace(string(body)))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", errors.New("token endpoint: нет access_token")
	}
	return out.AccessToken, nil
}

// decode — POST /v1/{token}:decode с integrity_verdict.
func (v *Verifier) decode(access, integrityToken string) (*Verdict, error) {
	reqURL := fmt.Sprintf(v.decodeURL, integrityToken)
	body := strings.NewReader(`{"integrity_verdict":{}}`)
	req, err := http.NewRequest(http.MethodPost, reqURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("decode: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Verdict *Verdict `json:"verdict"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if out.Verdict == nil {
		// Некоторые версии возвращают вердикт на верхнем уровне.
		var direct Verdict
		if err2 := json.Unmarshal(raw, &direct); err2 == nil && direct.RequestDetails.RequestPackageName != "" {
			return &direct, nil
		}
		return nil, errors.New("decode: нет verdict")
	}
	return out.Verdict, nil
}

func parseRSAKey(pemKey string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil {
		return nil, errors.New("playintegrity: private_key не PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if k, e2 := x509.ParsePKCS1PrivateKey(block.Bytes); e2 == nil {
			return k, nil
		}
		return nil, err
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("playintegrity: ключ не RSA")
	}
	return rsaKey, nil
}

func base64URLEncode(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}
