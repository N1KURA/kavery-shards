// Package testtee — фабрика синтетических цепочек Android Key Attestation
// ДЛЯ ТЕСТОВ/E2E (не используется в проде): тестовый корень подписывается
// сервером через env ATTEST_TEST_ROOT_PEM, digest APK — фиксированная
// константа, которую тестовый сервер обязан выставить в APK_CERT_SHA256.
//
// CA генерируется один раз (корень + промежуточный); под каждый challenge
// выпускается свой листовой сертификат с расширением KeyDescription —
// как в реальном AndroidKeyStore (challenge вшивается в ключ при генерации).
package testtee

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math"
	"math/big"
	mathrand "math/rand"
	"time"

	"shards/internal/model"
	"shards/internal/tee"
)

// TestAPKCertSHA256 — digest «сертификата подписи APK» в тестовых цепочках
// (sha256("kavery-shards-test-apk")). E2E-сервер обязан запускаться с
// APK_CERT_SHA256=4f1d13c0d256c01549529001282aff5fede6d2a4721ee4cfb03f7028b6892e15.
const TestAPKCertSHA256 = "4f1d13c0d256c01549529001282aff5fede6d2a4721ee4cfb03f7028b6892e15"

// TestPackage — пакет, вшиваемый в тестовые attestationApplicationId
// (совпадает с реальным applicationId клиента).
const TestPackage = tee.DefaultPackage

// CA — тестовый удостоверяющий центр: root → intermediate.
type CA struct {
	RootPEM  []byte
	RootCert *x509.Certificate
	RootKey  *ecdsa.PrivateKey // экспортируется для расширенных сценариев
	intKey   *ecdsa.PrivateKey
	intCert  *x509.Certificate
}

// NewCA — сгенерировать тестовый CA.
func NewCA() *CA {
	now := time.Now()
	rootKey, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	rootTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(9001),
		Subject:               pkix.Name{CommonName: "Test Attestation Root"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTpl, rootTpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		panic(err)
	}
	rootCert, _ := x509.ParseCertificate(rootDER)

	intKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	intTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(9002),
		Subject:               pkix.Name{CommonName: "Test Attestation Intermediate"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	intDER, _ := x509.CreateCertificate(rand.Reader, intTpl, rootCert, &intKey.PublicKey, rootKey)
	intCert, _ := x509.ParseCertificate(intDER)

	return &CA{
		RootPEM:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}),
		RootCert: rootCert,
		RootKey:  rootKey,
		intKey:   intKey,
		intCert:  intCert,
	}
}

// Config — tee.Config с тестовым корнем (ATTEST_TEST_ROOT_PEM-эквивалент).
func (ca *CA) Config(requireVerifiedBoot bool) tee.Config {
	return tee.Config{
		APKCertSHA256:       TestAPKCertSHA256,
		PackageNames:        []string{TestPackage},
		RequireVerifiedBoot: requireVerifiedBoot,
		TestRootPEM:         ca.RootPEM,
	}
}

// Options — параметры листового сертификата.
type Options struct {
	Challenge     []byte // байты challenge из device_challenges
	SecurityLevel int64  // 1 = TEE (по умолчанию), 2 = StrongBox, 0 = Software
	BootState     int64  // 0 = Verified (по умолчанию)
	Locked        bool   // true по умолчанию
	Package       string // по умолчанию TestPackage
	APKDigest     []byte // по умолчанию TestAPKCertSHA256
}

// Chain — выпущенная цепочка (лист → промежуточный → корень).
type Chain struct {
	RootPEM  []byte
	LeafKey  *ecdsa.PrivateKey
	ChainB64 []string // base64 DER, лист → корень
}

// Issue — выпустить цепочку под конкретный challenge.
func (ca *CA) Issue(o Options) *Chain {
	if o.SecurityLevel == 0 && o.BootState == 0 && !o.Locked && o.Package == "" && o.APKDigest == nil {
		// Дефолты «валидного устройства»: TEE, Verified, locked.
		o.Locked, o.SecurityLevel = true, 1
	}
	if o.Package == "" {
		o.Package = TestPackage
	}
	if o.APKDigest == nil {
		d, _ := hex.DecodeString(TestAPKCertSHA256)
		o.APKDigest = d
	}
	now := time.Now()
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTpl := &x509.Certificate{
		SerialNumber: big.NewInt(9003 + mathrand.Int63n(100000)),
		Subject:      pkix.Name{CommonName: "Android Keystore Key"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	leafTpl.ExtraExtensions = []pkix.Extension{{
		Id:    asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17},
		Value: buildKeyDescription(o),
	}}
	leafDER, _ := x509.CreateCertificate(rand.Reader, leafTpl, ca.intCert, &leafKey.PublicKey, ca.intKey)
	rootDER := ca.RootCert.Raw

	b64 := func(der []byte) string { return base64.StdEncoding.EncodeToString(der) }
	return &Chain{
		RootPEM:  ca.RootPEM,
		LeafKey:  leafKey,
		ChainB64: []string{b64(leafDER), b64(ca.intCert.Raw), b64(rootDER)},
	}
}

// Sign — ECDSA/SHA-256 подпись сообщения SHA256(challenge_hex|payload) листовым ключом.
func (c *Chain) Sign(challengeHex, payload string) string {
	msg := challengeHex + "|" + payload
	digest := sha256.Sum256([]byte(msg))
	sig, err := ecdsa.SignASN1(rand.Reader, c.LeafKey, digest[:])
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// Proof — model.DeviceProof для отправки в API.
func (c *Chain) Proof(challengeID, challengeHex, payload string) model.DeviceProof {
	return model.DeviceProof{
		ChallengeID:     challengeID,
		CertChain:       c.ChainB64,
		SignatureBase64: c.Sign(challengeHex, payload),
		PayloadHashHex:  "",
	}
}

// ── DER-строители KeyDescription ──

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
		hdr[0] = tag&0xE0 | 0x1F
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

func derSeq(items ...[]byte) []byte { return derTLV(0x30, concat(items...)) }
func derSet(items ...[]byte) []byte { return derTLV(0x31, concat(items...)) }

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

func derEnum(v int64) []byte   { return derTLV(0x0A, derInt(v)[2:]) }
func derOctet(b []byte) []byte { return derTLV(0x04, b) }
func derUTF8(s string) []byte  { return derTLV(0x0C, []byte(s)) }

func derBool(v bool) []byte {
	x := byte(0)
	if v {
		x = 0xFF
	}
	return derTLV(0x01, []byte{x})
}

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

func buildKeyDescription(o Options) []byte {
	rot := derSeq(derOctet([]byte("vbkey-test")), derBool(o.Locked), derEnum(o.BootState), derOctet([]byte("vbhash")))
	appIDInner := derSeq(
		derSet(derSeq(derUTF8(o.Package), derInt(1))),
		derSet(derOctet(o.APKDigest)),
	)
	// Layout РЕАЛЬНЫХ устройств (полевой баг CI #96): [709]
	// attestationApplicationId — в softwareEnforced (имя пакета и дайджесты
	// подписи APK передаёт Keystore в userspace, TEE лишь записывает blobs),
	// [704] RootOfTrust — в teeEnforced. Раньше фикстура клала [709] в
	// teeEnforced — парсер тестировался не против того, что присылает живой
	// телефон, и в поле все аттестации падали с apk_package_mismatch.
	software := derSeq(derCtx(709, derOctet(appIDInner)))
	teeList := derSeq(derCtx(704, rot))
	return derSeq(
		derInt(4),                // attestationVersion
		derEnum(o.SecurityLevel), // attestationSecurityLevel
		derInt(100),              // keyMintVersion
		derEnum(o.SecurityLevel), // keyMintSecurityLevel
		derOctet(o.Challenge),    // challenge
		derOctet([]byte{}),       // uniqueId
		software,                 // softwareEnforced
		teeList,                  // teeEnforced
	)
}

// ── Генератор трассы (валидная пешеходная трасса к осколку) ──

// Walk — 20 точек × 250 мс, движение К осколку со скоростью vMS,
// старт startM от осколка. Живые датчики (acc std > 0.25, gyro/mag не
// константны, heading плавный). Финал в startM - vMS*4.75 м.
func Walk(spawn model.GeoPoint, startM, vMS float64) []model.SensorSample {
	first := model.GeoPoint{Lat: spawn.Lat - startM/111320.0, Lng: spawn.Lng}
	trace := make([]model.SensorSample, 0, 20)
	phase := 0.0
	for i := 0; i < 20; i++ {
		t := int64(i) * 250
		d := vMS * float64(t) / 1000.0
		acc := 9.8 + 1.2*math.Sin(phase) + rand01()*0.4 - 0.2
		phase += 1.1
		trace = append(trace, model.SensorSample{
			TMS:        t,
			Lat:        first.Lat + d/111320.0,
			Lng:        first.Lng,
			AccuracyM:  8,
			AccM:       acc,
			GyroM:      0.05 + rand01()*0.08,
			MagM:       47 + rand01()*3,
			HeadingDeg: 5 + rand01()*10,
		})
	}
	return trace
}

// WalkTraceHash — SHA256(canonical_json(trace)): ровно та же сериализация,
// что на сервере (json.Marshal []model.SensorSample).
func WalkTraceHash(trace []model.SensorSample) string {
	b, err := json.Marshal(trace)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// rand01 — случайная добавка живости датчикам в тестах.
func rand01() float64 { return mathrand.Float64() }
