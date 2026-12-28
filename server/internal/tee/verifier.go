package tee

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// Ошибки проверки (тексты попадают в HTTP-ответы; ТЗ п.2/п.9).
var (
	ErrEmptyChain      = errors.New("device_attestation: пустая цепочка сертификатов")
	ErrBadCertificate  = errors.New("device_attestation: невалидный сертификат в цепочке")
	ErrRootUnknown     = errors.New("device_attestation: цепочка не от корня Google")
	ErrChallenge       = errors.New("device_attestation: challenge не совпадает с выданным")
	ErrTEERequired     = errors.New("tee_required: аттестация не из TEE/StrongBox")
	ErrBootUnverified  = errors.New("device_attestation: verified boot не подтверждён")
	ErrApkCertMismatch = errors.New("apk_cert_mismatch: сертификат подписи APK не совпадает")
	ErrPackageMismatch = errors.New("apk_package_mismatch: пакет приложения не совпадает")
	ErrSignature       = errors.New("device_signature_invalid: подпись challenge не прошла")
)

// DefaultPackage — ожидаемый applicationId APK (ТЗ п.2: пакет app.kavery.shards).
const DefaultPackage = "app.kavery.shards.kavery_shards"

// Config — параметры верификатора TEE-аттестации.
type Config struct {
	// APKCertSHA256 — SHA-256 (hex) сертификата подписи APK (env APK_CERT_SHA256,
	// обязателен): если пуст — аттестации отклоняются (fail-closed, ТЗ п.2.3).
	APKCertSHA256 string
	// PackageNames — allowlist ожидаемых пакетов из attestationApplicationId
	// (env APK_PACKAGE: значения через запятую; пусто → DefaultPackage —
	// applicationId клиента). Совпадение с ЛЮБЫМ элементом проходит проверку
	// (ТЗ п.2); текст ошибки называет ожидаемое и фактическое — диагноз
	// прямо по сообщению на экране телефона.
	PackageNames []string
	// RequireVerifiedBoot — требовать verifiedBootState == Verified и залоченный
	// загрузчик (env REQUIRE_VERIFIED_BOOT, дефолт true; false — только для отладки
	// на своём устройстве через env, не в коде).
	RequireVerifiedBoot bool
	// TestRootPEM — тестовый корень (env ATTEST_TEST_ROOT_PEM; ТОЛЬКО тесты:
	// в проде допускаются исключительно корни Google).
	TestRootPEM []byte
	// Now — время для проверки сроков сертификатов (подменяется в тестах).
	Now func() time.Time
}

// Result — успешная проверка.
type Result struct {
	Challenge      []byte // байты challenge из расширения (сверены с выданным)
	SecurityLevel  int64  // 1 = TrustedEnvironment, 2 = StrongBox
	VerifiedBoot   int64  // 0 = Verified
	DeviceLocked   bool
	Packages       []string
	SignCertDigest string // найденный digest сертификата подписи APK (hex)
	KeyFingerprint string // SHA256(pubkey SPKI) hex — device_key_fp
}

// roots — пул доверенных корней: Google (+ тестовый, если задан).
func (c Config) roots() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	ok := pool.AppendCertsFromPEM([]byte(googleRootRSAPem))
	ok = pool.AppendCertsFromPEM([]byte(googleRootECPem)) || ok
	if !ok {
		return nil, errors.New("tee: вшитые корни Google не распознаны")
	}
	if len(c.TestRootPEM) > 0 {
		// Тестовый корень: цепочки, подписанные им, принимаются только когда
		// env ATTEST_TEST_ROOT_PEM задан (в проде переменная не выставляется).
		if !pool.AppendCertsFromPEM(c.TestRootPEM) {
			return nil, errors.New("tee: ATTEST_TEST_ROOT_PEM не распознан")
		}
	}
	return pool, nil
}

// VerifyChain — проверить цепочку сертификатов до доверенного корня.
func (c Config) VerifyChain(certs []*x509.Certificate) (*x509.Certificate, error) {
	if len(certs) == 0 {
		return nil, ErrEmptyChain
	}
	for _, cert := range certs {
		if cert == nil {
			return nil, ErrBadCertificate
		}
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	intermediates := x509.NewCertPool()
	for _, cert := range certs[1:] {
		intermediates.AddCert(cert)
	}
	roots, err := c.roots()
	if err != nil {
		return nil, err
	}
	opts := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
	}
	if _, err := certs[0].Verify(opts); err != nil {
		// Различаем «не наш корень» и битую цепочку подписей для понятных ошибок.
		if strings.Contains(err.Error(), "unknown authority") {
			return nil, ErrRootUnknown
		}
		return nil, fmt.Errorf("%w: %v", ErrRootUnknown, err)
	}
	return certs[0], nil
}

// Verify — полная проверка device_attestation (ТЗ п.2):
//   - цепочка до вшитого корня Google (или тестового в тестах);
//   - challenge из расширения == выданный (байт-в-байт);
//   - attestationSecurityLevel == TEE/StrongBox;
//   - verified boot (опционально REQUIRE_VERIFIED_BOOT=false);
//   - пакет и SHA-256 сертификата подписи APK из attestationApplicationId;
//   - подпись signature_base64 над SHA256(challenge_hex|payload) листовым ключом.
//
// payload — серверная строка полезной нагрузки: для register/scan —
// payload_hash_hex клиента (может быть пустой), для attestation —
// spawn_id|trace_hash (сервер строит сам, клиентское поле не доверено).
func (c Config) Verify(chainB64 []string, signatureB64, challengeHex, payload string) (*Result, error) {
	certs := make([]*x509.Certificate, 0, len(chainB64))
	for i, s := range chainB64 {
		der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
		if err != nil || len(der) == 0 {
			return nil, fmt.Errorf("%w: сертификат %d не base64-DER", ErrBadCertificate, i)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("%w: сертификат %d: %v", ErrBadCertificate, i, err)
		}
		certs = append(certs, cert)
	}
	leaf, err := c.VerifyChain(certs)
	if err != nil {
		return nil, err
	}

	kd, err := parseKeyDescription(leaf)
	if err != nil {
		return nil, err
	}

	// challenge байт-в-байт.
	want, err := hex.DecodeString(strings.ToLower(strings.TrimPrefix(challengeHex, "0x")))
	if err != nil {
		return nil, ErrChallenge
	}
	if string(kd.Challenge) != string(want) {
		return nil, ErrChallenge
	}

	// TEE/StrongBox; Software(0) → tee_required.
	if kd.AttestationSecLevel != SecurityTrustedEnvironment && kd.AttestationSecLevel != SecurityStrongBox {
		return nil, ErrTEERequired
	}

	// Verified boot (ТЗ п.2: Verified(0) при REQUIRE_VERIFIED_BOOT=true).
	if c.RequireVerifiedBoot {
		if !kd.HasRootOfTrust || kd.VerifiedBootState != BootVerified || !kd.DeviceLocked {
			return nil, ErrBootUnverified
		}
	}

	// Пакет приложения: allowlist (совпадение с любым из ожидаемых).
	wantPkgs := c.PackageNames
	if len(wantPkgs) == 0 {
		wantPkgs = []string{DefaultPackage}
	}
	pkgOK := false
	for _, want := range wantPkgs {
		for _, p := range kd.Packages {
			if p == want {
				pkgOK = true
				break
			}
		}
		if pkgOK {
			break
		}
	}
	if !pkgOK {
		// Ошибка называет ожидаемое и фактическое — диагноз по тексту прямо
		// на экране телефона, без серверных логов (полевой баг CI #96: на
		// живом устройстве Packages приходил пустым из-за [709]-парсинга).
		return nil, fmt.Errorf("%w: ожидается один из [%s], в аттестации устройства: [%s]",
			ErrPackageMismatch, strings.Join(wantPkgs, ", "), strings.Join(kd.Packages, ", "))
	}

	// SHA-256 сертификата подписи APK — обязательная проверка (ТЗ п.2.3).
	wantCert, err := normalizeHex(c.APKCertSHA256)
	if err != nil || wantCert == "" {
		return nil, fmt.Errorf("%w: APK_CERT_SHA256 не задан на сервере (fail-closed)", ErrApkCertMismatch)
	}
	found := ""
	for _, d := range kd.SignatureDigests {
		if hex.EncodeToString(d) == wantCert {
			found = wantCert
			break
		}
	}
	if found == "" {
		return nil, ErrApkCertMismatch
	}

	// Подпись challenge листовым (TEE) ключом: SHA256(challenge_hex|payload).
	msg := challengeHex + "|" + payload
	variant, serr := verifySignature(leaf.PublicKey, []byte(msg), signatureB64)
	if serr != nil {
		// Полевая диагностика: причина и длины — в лог сервера И в текст
		// ошибки (он попадает на экран телефона): диагноз без ssh на VPS.
		log.Printf("[tee] attestation: подпись challenge не прошла: %v (msg_len=%d, sig_b64_len=%d, key=%T)",
			serr, len(msg), len(signatureB64), leaf.PublicKey)
		return nil, fmt.Errorf("%w (%v)", ErrSignature, serr)
	}
	if variant == SigVariantDoubleHash {
		// Подпись старой сборкой с двойным хешированием — работает, но видно
		// в логе: после обновления APK строка должна исчезнуть.
		log.Printf("[tee] attestation: подпись принята как двойной SHA-256 (старый APK с багом CI #104) — msg_len=%d", len(msg))
	}

	return &Result{
		Challenge:      kd.Challenge,
		SecurityLevel:  kd.AttestationSecLevel,
		VerifiedBoot:   kd.VerifiedBootState,
		DeviceLocked:   kd.DeviceLocked,
		Packages:       kd.Packages,
		SignCertDigest: found,
		KeyFingerprint: fingerprint(leaf.PublicKey),
	}, nil
}

// normalizeHex — hex в нижний регистр без разделителей; "" допустим.
func normalizeHex(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, ":", "")
	_, err := hex.DecodeString(s)
	if err != nil || len(s)%2 != 0 {
		return "", errors.New("tee: ожидается hex-строка")
	}
	return s, nil
}

// ParseTestRoot — разобрать PEM (для тестов/env) в сертификат.
func ParseTestRoot(pemBytes []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	rest := pemBytes
	for {
		block, remain := pem.Decode(rest)
		if block == nil {
			break
		}
		rest = remain
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		out = append(out, cert)
	}
	return out, nil
}

// HashCertDER — SHA-256 DER-сертификата в hex (вспомогательное для тестов/README).
func HashCertDER(der []byte) string {
	h := sha256.Sum256(der)
	return hex.EncodeToString(h[:])
}
