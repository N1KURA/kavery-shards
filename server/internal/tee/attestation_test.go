package tee

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"log"
	"math/big"
	"strings"
	"testing"
	"time"
)

// ── DER-строители для синтетических KeyDescription ──

func derLen(n int) []byte {
	if n < 0x80 {
		return []byte{byte(n)}
	}
	var b []byte
	for v := n; v > 0; v >>= 8 {
		b = append([]byte{byte(v)}, b...)
	}
	return append([]byte{byte(0x80 | len(b))}, b...)
}

func derTLV(tag byte, content []byte, tagNum ...uint64) []byte {
	hdr := []byte{tag}
	if len(tagNum) > 0 && tagNum[0] > 30 {
		hdr[0] = tag&0xE0 | 0x1F // сохранить биты класса, номер тега — продолжением
		v := tagNum[0]
		var tb []byte
		for v > 0 {
			tb = append([]byte{byte(v & 0x7F)}, tb...)
			v >>= 7
		}
		for i := range tb {
			if i < len(tb)-1 {
				tb[i] |= 0x80
			}
		}
		hdr = append(hdr, tb...)
	}
	return append(append(hdr, derLen(len(content))...), content...)
}

func derSeq(items ...[]byte) []byte {
	return derTLV(0x30, concat(items...))
}

func derSet(items ...[]byte) []byte {
	return derTLV(0x31, concat(items...))
}

func derInt(v int64) []byte {
	if v == 0 {
		return derTLV(0x02, []byte{0})
	}
	var b []byte
	neg := v < 0
	abs := v
	if neg {
		abs = -v
	}
	for abs > 0 {
		b = append([]byte{byte(abs)}, b...)
		abs >>= 8
	}
	if !neg && b[0]&0x80 != 0 {
		b = append([]byte{0}, b...)
	}
	return derTLV(0x02, b)
}

func derEnum(v int64) []byte {
	b := derInt(v)[2:] // содержимое INTEGER
	return derTLV(0x0A, b)
}

func derOctet(b []byte) []byte { return derTLV(0x04, b) }

func derBool(v bool) []byte {
	x := byte(0)
	if v {
		x = 0xFF
	}
	return derTLV(0x01, []byte{x})
}

func derUTF8(s string) []byte { return derTLV(0x0C, []byte(s)) }

// derCtx — EXPLICIT контекстный тег [n] (constructed, высокий номер ок).
func derCtx(n uint64, content []byte) []byte {
	return derTLV(0xA0, content, n)
}

func concat(items ...[]byte) []byte {
	var out []byte
	for _, it := range items {
		out = append(out, it...)
	}
	return out
}

// buildKeyDescription — DER KeyDescription по параметрам сценария (фикстурный
// layout: [709] в teeEnforced). Для layout реального телефона —
// buildKeyDescriptionLoc с appIDInSoftware=true.
func buildKeyDescription(challenge []byte, secLevel int64, bootState int64, locked bool, pkg string, apkDigest []byte) []byte {
	return buildKeyDescriptionLoc(challenge, secLevel, bootState, locked, pkg, apkDigest, false)
}

// buildKeyDescriptionLoc — DER KeyDescription с выбором размещения [709]
// attestationApplicationId: appIDInSoftware=false — фикстурный layout (в
// teeEnforced), true — как на РЕАЛЬНЫХ устройствах (в softwareEnforced:
// имя пакета и дайджесты APK передаёт Keystore в userspace; полевой баг
// CI #96 — парсер искал тег только в teeEnforced).
// Имя пакета — OCTET_STRING (тег 4) — строго по ASN.1-модуле KeyMint:
// AttestationPackageInfo ::= SEQUENCE { package_name OCTET_STRING,
// version INTEGER }. Полевой баг CI #103: старые фикстуры кодировали
// имя UTF8String'ом, а парсер собирал имена только из тега 12 —
// на живом телефоне (реальный Keystore кодирует OCTET_STRING) Packages
// был пуст → 403 apk_package_mismatch.
func buildKeyDescriptionLoc(challenge []byte, secLevel int64, bootState int64, locked bool, pkg string, apkDigest []byte, appIDInSoftware bool) []byte {
	appIDInner := derSeq(
		derSet(derSeq(derOctet([]byte(pkg)), derInt(1))),
		derSet(derOctet(apkDigest)),
	)
	return buildKeyDescriptionAppID(challenge, secLevel, bootState, locked, appIDInner, appIDInSoftware)
}

// buildKeyDescriptionAppID — как buildKeyDescriptionLoc, но содержимое
// AttestationApplicationId (appIDInner) задаётся вызывающим целиком —
// для проверки толерантности парсера к формам кодирования.
func buildKeyDescriptionAppID(challenge []byte, secLevel int64, bootState int64, locked bool, appIDInner []byte, appIDInSoftware bool) []byte {
	rot := derSeq(derOctet([]byte("vbkey-test")), derBool(locked), derEnum(bootState), derOctet([]byte("vbhash")))
	if appIDInSoftware {
		// Реальный телефон: [709] в softwareEnforced, [704] — в teeEnforced.
		return derSeq(
			derInt(4),                                 // attestationVersion
			drEnum(secLevel),                          // attestationSecurityLevel
			drInt(100),                                // keyMintVersion
			drEnum(secLevel),                          // keyMintSecurityLevel
			drOctet(challenge),                        // challenge
			drOctet([]byte{}),                         // uniqueId
			drSeq(drCtx(709, derOctet(appIDInner))),   // softwareEnforced
			drSeq(drCtx(704, rot)),                    // teeEnforced
		)
	}
	return derSeq(
		derInt(4),           // attestationVersion
		drEnum(secLevel),    // attestationSecurityLevel
		drInt(100),          // keyMintVersion
		drEnum(secLevel),    // keyMintSecurityLevel
		drOctet(challenge),  // challenge
		drOctet([]byte{}),   // uniqueId
		drSeq(),             // softwareEnforced
		drSeq(drCtx(704, rot), drCtx(709, derOctet(appIDInner))), // teeEnforced
	)
}

// makeChainAppID — цепочка с произвольным содержимым тега [709]
// (размещение в softwareEnforced, как на живых устройствах; RootOfTrust
// без verified boot — для тестов парсера RequireVerifiedBoot не включать).
func makeChainAppID(t *testing.T, challenge []byte, secLevel int64, appIDInner []byte) *chainFixture {
	t.Helper()
	return makeChainRaw(t, buildKeyDescriptionAppID(challenge, secLevel, 0, true, appIDInner, true))
}

// chainFixture — тестовая цепочка root → intermediate → leaf с расширением.
type chainFixture struct {
	Root     *x509.Certificate
	RootPEM  []byte
	LeafKey  *ecdsa.PrivateKey
	Leaf     *x509.Certificate
	ChainB64 []string // base64 DER, лист → корень
}

func makeChain(t *testing.T, challenge []byte, secLevel int64, bootState int64, locked bool, pkg string, apkDigest []byte) *chainFixture {
	return makeChainExt(t, challenge, secLevel, bootState, locked, pkg, apkDigest, false)
}

// makeChainExt — makeChain с выбором размещения [709]
// (appIDInSoftware=true — layout реального телефона, см. buildKeyDescriptionLoc).
func makeChainExt(t *testing.T, challenge []byte, secLevel int64, bootState int64, locked bool, pkg string, apkDigest []byte, appIDInSoftware bool) *chainFixture {
	t.Helper()
	return makeChainRaw(t, buildKeyDescriptionLoc(challenge, secLevel, bootState, locked, pkg, apkDigest, appIDInSoftware))
}

// makeChainRaw — цепочка root → intermediate → leaf с заданным значением
// расширения аттестации на листе (для произвольных сценариев кодирования
// тега [709]).
func makeChainRaw(t *testing.T, extensionValue []byte) *chainFixture {
	t.Helper()
	now := time.Now()
	// Корень.
	rootKey, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	rootTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Attestation Root"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTpl, rootTpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatalf("root: %v", err)
	}
	rootCert, _ := x509.ParseCertificate(rootDER)

	// Промежуточный.
	intKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	intTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "Test Attestation Intermediate"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	intDER, err := x509.CreateCertificate(rand.Reader, intTpl, intCert, &intKey.PublicKey, rootKey)
	if err != nil {
		t.Fatalf("intermediate: %v", err)
	}
	intCert, _ := x509.ParseCertificate(intDER)

	// Лист с расширением аттестации.
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "Android Keystore Key"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	leafTpl.ExtraExtensions = []pkix.Extension{{
		Id:    asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17},
		Value: extensionValue,
	}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTpl, intCert, &leafKey.PublicKey, intKey)
	if err != nil {
		t.Fatalf("leaf: %v", err)
	}
	leafCert, _ := x509.ParseCertificate(leafDER)

	rootPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})
	return &chainFixture{
		Root:    rootCert,
		RootPEM: rootPEM,
		LeafKey: leafKey,
		Leaf:    leafCert,
		ChainB64: []string{
			encodeB64(leafDER), encodeB64(intDER), encodeB64(rootDER),
		},
	}
}

func encodeB64(der []byte) string { return base64.StdEncoding.EncodeToString(der) }

// signChallenge — подпись сообщения ECDSA/SHA-256 листовым ключом (base64 DER).
func signChallenge(f *chainFixture, message []byte) string {
	digest := sha256.Sum256(message)
	sig, err := ecdsa.SignASN1(rand.Reader, f.LeafKey, digest[:])
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// ── Тесты ──

func TestGoogleRootsParse(t *testing.T) {
	pool, err := Config{}.roots()
	if err != nil {
		t.Fatalf("вшитые корни Google не распознаны: %v", err)
	}
	certs, err := ParseTestRoot([]byte(googleRootRSAPem))
	if err != nil || len(certs) == 0 {
		t.Fatalf("RSA-корень Google: %v", err)
	}
	if _, err := ParseTestRoot([]byte(googleRootECPem)); err != nil {
		t.Fatalf("EC-корень Google: %v", err)
	}
	_ = pool
}

func TestVerifyPositive(t *testing.T) {
	f := makeChain(t, []byte("challenge-1"), 1, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{
		APKCertSHA256:       make32hex(0xAA),
		RequireVerifiedBoot: true,
		TestRootPEM:         f.RootPEM,
	}
	chHex := hex.EncodeToString([]byte("challenge-1"))
	res, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, "")
	if err != nil {
		t.Fatalf("положительный сценарий должен пройти: %v", err)
	}
	if res.SecurityLevel != 1 {
		t.Fatalf("security level: %d", res.SecurityLevel)
	}
	if len(res.KeyFingerprint) != 64 {
		t.Fatalf("device_key_fp: %s", res.KeyFingerprint)
	}
	if res.Packages[0] != DefaultPackage {
		t.Fatalf("package: %v", res.Packages)
	}
}

func TestVerifyChallengeMismatch(t *testing.T) {
	f := makeChain(t, []byte("challenge-1"), 1, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("challenge-1"))
	if _, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, hex.EncodeToString([]byte("other"))); err == nil {
		t.Fatal("чужой challenge должен отклоняться (ErrChallenge)")
	}
}

func TestVerifySoftwareLevel(t *testing.T) {
	f := makeChain(t, []byte("c"), 0, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	if _, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, ""); err != ErrTEERequired {
		t.Fatalf("Software-уровень → tee_required, получили: %v", err)
	}
}

func TestVerifyBootUnverified(t *testing.T) {
	f := makeChain(t, []byte("c"), 1, 2, false, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM, RequireVerifiedBoot: true}
	chHex := hex.EncodeToString([]byte("c"))
	if _, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, ""); err == nil {
		t.Fatal("SelfSigned/Unverified boot должен отклоняться")
	}
	// REQUIRE_VERIFIED_BOOT=false (отладка через env) — проходит по boot.
	cfg2 := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM, RequireVerifiedBoot: false}
	if _, err := cfg2.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, ""); err != nil {
		t.Fatalf("REQUIRE_VERIFIED_BOOT=false: %v", err)
	}
}

func TestVerifyApkCertMismatch(t *testing.T) {
	f := makeChain(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xBB))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	if _, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, ""); err == nil {
		t.Fatal("чужой digest APK должен отклоняться (apk_cert_mismatch)")
	}
	// Fail-closed: APK_CERT_SHA256 не задан.
	cfg2 := Config{TestRootPEM: f.RootPEM}
	if _, err := cfg2.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, ""); err == nil {
		t.Fatal("без APK_CERT_SHA256 аттестация обязана отклоняться")
	}
}

func TestVerifyPackageMismatch(t *testing.T) {
	f := makeChain(t, []byte("c"), 1, 0, true, "com.fake.app", make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	if _, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, ""); err == nil {
		t.Fatal("чужой пакет должен отклоняться")
	}
}

func TestVerifySignatureInvalid(t *testing.T) {
	f := makeChain(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA))
	other := makeChain(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	if _, err := cfg.Verify(f.ChainB64, signChallenge(other, []byte(chHex+"|")), chHex, ""); err == nil {
		t.Fatal("подпись чужим ключом должна отклоняться")
	}
	// Подпись над другим payload — тоже отказ.
	if _, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|otherpayload")), chHex, ""); err == nil {
		t.Fatal("подпись над другим payload должна отклоняться")
	}
}

// signChallengeDoubleHash — подпись как у СТАРЫХ APK (полевой баг CI #104):
// SHA256withECDSA над уже посчитанным SHA-256(message) →
// ECDSA(SHA256(SHA256(message))).
func signChallengeDoubleHash(f *chainFixture, message []byte) string {
	first := sha256.Sum256(message)
	digest := sha256.Sum256(first[:])
	sig, err := ecdsa.SignASN1(rand.Reader, f.LeafKey, digest[:])
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// TestVerifySignatureDoubleHash — подпись старых сборок (двойной SHA-256)
// принимается: тот же ключ/challenge/payload, отличается только порядок
// хеширования (совместимость с уже установленными APK, не ослабление).
func TestVerifySignatureDoubleHash(t *testing.T) {
	f := makeChain(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	if _, err := cfg.Verify(f.ChainB64, signChallengeDoubleHash(f, []byte(chHex+"|")), chHex, ""); err != nil {
		t.Fatalf("двойной SHA-256 (старый APK) должен приниматься: %v", err)
	}
}

// TestVerifySignatureRawRS — raw-формат r||s (32+32) принимается наравне с
// DER (часть провайдеров отдаёт подпись без DER-обёртки).
func TestVerifySignatureRawRS(t *testing.T) {
	f := makeChain(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	digest := sha256.Sum256([]byte(chHex + "|"))
	r, s, err := ecdsa.Sign(rand.Reader, f.LeafKey, digest[:])
	if err != nil {
		t.Fatalf("ecdsa.Sign: %v", err)
	}
	raw := make([]byte, 64)
	r.FillBytes(raw[:32])
	s.FillBytes(raw[32:])
	if _, err := cfg.Verify(f.ChainB64, base64.StdEncoding.EncodeToString(raw), chHex, ""); err != nil {
		t.Fatalf("raw r||s должен приниматься: %v", err)
	}
}

// TestVerifySignatureGarbage — мусорные подписи отклоняются с ErrSignature;
// причина попадает в текст ошибки (полевая диагностика на экране телефона).
func TestVerifySignatureGarbage(t *testing.T) {
	f := makeChain(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	cases := map[string]string{
		"пустая":         "",
		"не base64":      "!!!не-base64!!!",
		"мусорные байты": base64.StdEncoding.EncodeToString([]byte{0x30, 0x03, 0x02, 0x01, 0x00}),
	}
	for name, sig := range cases {
		_, err := cfg.Verify(f.ChainB64, sig, chHex, "")
		if err == nil {
			t.Fatalf("%s: подпись должна отклоняться", name)
		}
		if !errors.Is(err, ErrSignature) {
			t.Fatalf("%s: ожидается ErrSignature, получено: %v", name, err)
		}
		if !strings.Contains(err.Error(), "tee:") {
			t.Fatalf("%s: причина должна попадать в текст ошибки: %v", name, err)
		}
	}
}

func TestVerifyRootUnknown(t *testing.T) {
	// Цепочка без тестового корня в пуле (TestRootPEM не задан) — отказ.
	f := makeChain(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA)}
	chHex := hex.EncodeToString([]byte("c"))
	if _, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, ""); err == nil {
		t.Fatal("цепочка без доверенного корня должна отклоняться")
	}
}

func TestStrongBoxLevel(t *testing.T) {
	f := makeChain(t, []byte("c"), 2, 0, true, DefaultPackage, make32(0x11))
	cfg := Config{APKCertSHA256: make32hex(0x11), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	res, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|spawn|tracehash")), chHex, "spawn|tracehash")
	if err != nil {
		t.Fatalf("StrongBox: %v", err)
	}
	if res.SecurityLevel != 2 {
		t.Fatalf("security level: %d", res.SecurityLevel)
	}
}

// ── Полевой баг CI #96: [709] attestationApplicationId на реальных
// устройствах живёт в softwareEnforced — раньше искали только в
// teeEnforced, kd.Packages на живом телефоне был пуст → 403
// apk_package_mismatch. ──

func TestVerifyPackageSoftwareEnforced(t *testing.T) {
	// Layout настоящего телефона: [709] в softwareEnforced, [704] — в tee.
	f := makeChainExt(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA), true)
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	res, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, "")
	if err != nil {
		t.Fatalf("пакет из softwareEnforced (реальный телефон) должен приниматься: %v", err)
	}
	if len(res.Packages) != 1 || res.Packages[0] != DefaultPackage {
		t.Fatalf("packages: %v", res.Packages)
	}
}

func TestVerifyPackageAllowlist(t *testing.T) {
	// APK_PACKAGE — allowlist через запятую: совпадение с любым элементом
	// («терпим к обоим» значениям).
	f := makeChainExt(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA), true)
	cfg := Config{
		APKCertSHA256: make32hex(0xAA),
		PackageNames:  []string{"app.kavery.shards", DefaultPackage},
		TestRootPEM:   f.RootPEM,
	}
	chHex := hex.EncodeToString([]byte("c"))
	if _, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, ""); err != nil {
		t.Fatalf("второй элемент allowlist должен проходить: %v", err)
	}
}

func TestVerifyPackageMismatchMessage(t *testing.T) {
	// Текст ошибки называет ожидаемый И фактический пакеты — диагноз по
	// сообщению на экране телефона без серверных логов.
	f := makeChainExt(t, []byte("c"), 1, 0, true, "com.fake.app", make32(0xAA), true)
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	_, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, "")
	if !errors.Is(err, ErrPackageMismatch) {
		t.Fatalf("ожидаем ErrPackageMismatch, получили: %v", err)
	}
	if !strings.Contains(err.Error(), "com.fake.app") || !strings.Contains(err.Error(), DefaultPackage) {
		t.Fatalf("в ошибке должны быть фактический и ожидаемый пакеты: %v", err)
	}
}

func make32(seed byte) []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = seed ^ byte(i)
	}
	return b
}

func make32hex(seed byte) string { return hex.EncodeToString(make32(seed)) }

// ── Полевой баг CI #103 (APK #103, 4de2aa0): по ASN.1-модуле KeyMint
// AttestationPackageInfo.package_name — OCTET_STRING (тег 4); старый
// парсер собирал имена только из UTF8String (тег 12), на живом телефоне
// Packages=[] → 403 apk_package_mismatch. ──

// appIDInnerWith — AttestationApplicationId: package_infos SET OF
// AttestationPackageInfo + signature_digests SET OF OCTET_STRING;
// nameTLV — кодировка имени пакета (derOctet как у Keystore / derUTF8).
func appIDInnerWith(nameTLV func([]byte) []byte, pkgs []string, apkDigest []byte) []byte {
	infos := make([][]byte, 0, len(pkgs))
	for i, p := range pkgs {
		infos = append(infos, derSeq(nameTLV([]byte(p)), derInt(int64(1+i))))
	}
	return derSeq(derSet(infos...), derSet(derOctet(apkDigest)))
}

func TestPackageNameIsOctetString(t *testing.T) {
	// Стандартное кодирование Keystore: имя пакета — OCTET_STRING.
	f := makeChain(t, []byte("c"), 1, 0, true, DefaultPackage, make32(0xAA))
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM, RequireVerifiedBoot: true}
	chHex := hex.EncodeToString([]byte("c"))
	res, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, "")
	if err != nil {
		t.Fatalf("OCTET_STRING package_name (реальный Keystore) должен приниматься: %v", err)
	}
	if len(res.Packages) != 1 || res.Packages[0] != DefaultPackage {
		t.Fatalf("packages: %v", res.Packages)
	}
	if res.SignCertDigest != make32hex(0xAA) {
		t.Fatalf("digest подписи APK потерян: %s", res.SignCertDigest)
	}
}

func TestPackageNameUTF8Tolerated(t *testing.T) {
	// Экзотические кодировщики (старые фикстуры): UTF8String в package_name —
	// тоже распознаётся.
	inner := appIDInnerWith(func(b []byte) []byte { return derUTF8(string(b)) }, []string{DefaultPackage}, make32(0xAA))
	f := makeChainAppID(t, []byte("c"), 1, inner)
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	res, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, "")
	if err != nil {
		t.Fatalf("UTF8String package_name должен тоже приниматься: %v", err)
	}
	if len(res.Packages) != 1 || res.Packages[0] != DefaultPackage {
		t.Fatalf("packages: %v", res.Packages)
	}
}

func TestPackageNameMultipleInfos(t *testing.T) {
	// SET OF с двумя AttestationPackageInfo: allowlist находит ожидаемый
	// пакет (перебор SET'а, не только первый элемент).
	inner := appIDInnerWith(derOctet, []string{"com.other.app", DefaultPackage}, make32(0xAA))
	f := makeChainAppID(t, []byte("c"), 1, inner)
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	res, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, "")
	if err != nil {
		t.Fatalf("второй package_info должен находить ожидаемый пакет: %v", err)
	}
	if len(res.Packages) != 2 || res.Packages[1] != DefaultPackage {
		t.Fatalf("packages: %v", res.Packages)
	}
}

func TestPackageName32BytesNotADigest(t *testing.T) {
	// Регресс эвристики: имя пакета ровно 32 байта должно попасть в
	// Packages (структурный разбор), а НЕ в SignatureDigests (старый
	// walk складывал туда любые 32-байтовые OCTET_STRING).
	pkg := "com.example." + strings.Repeat("a", 20) // ровно 32 печатных байта
	if len(pkg) != 32 {
		t.Fatalf("подготовка: длина %d", len(pkg))
	}
	inner := appIDInnerWith(derOctet, []string{pkg}, make32(0xAA))
	f := makeChainAppID(t, []byte("c"), 1, inner)
	cfg := Config{APKCertSHA256: make32hex(0xAA), PackageNames: []string{pkg}, TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	res, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, "")
	if err != nil {
		t.Fatalf("32-байтовое имя пакета должно приниматься: %v", err)
	}
	if len(res.Packages) != 1 || res.Packages[0] != pkg {
		t.Fatalf("packages: %q", res.Packages)
	}
	if res.SignCertDigest != make32hex(0xAA) {
		t.Fatalf("digest подписи APK перепутан с именем пакета: %s", res.SignCertDigest)
	}
}

func TestPackagesEmptyLogsRawTag709(t *testing.T) {
	// Требование диагностики: если парсер не находит пакетов — в лог
	// сервера уходят сырые байты тега [709] (hex) и место находки.
	prev := log.Writer()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	// AttestationApplicationId без имён пакета: SET с INTEGER'ом вместо
	// AttestationPackageInfo.
	inner := derSeq(derSet(derInt(7)), derSet(derOctet(make32(0xAA))))
	f := makeChainAppID(t, []byte("c"), 1, inner)
	cfg := Config{APKCertSHA256: make32hex(0xAA), TestRootPEM: f.RootPEM}
	chHex := hex.EncodeToString([]byte("c"))
	_, err := cfg.Verify(f.ChainB64, signChallenge(f, []byte(chHex+"|")), chHex, "")
	if !errors.Is(err, ErrPackageMismatch) {
		t.Fatalf("ожидаем ErrPackageMismatch, получили: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "[tee]") || !strings.Contains(out, "raw hex") || !strings.Contains(out, "softwareEnforced") {
		t.Fatalf("ожидается debug-лог с сырыми байтами [709] и местом находки, получено: %q", out)
	}
}
