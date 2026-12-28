package tee

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
)

// attestationOID — Android Key Attestation extension.
var attestationOID = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 1, 17}

// SecurityLevel расширения KeyDescription (ТЗ п.2: TEE/StrongBox, Software — отказ).
const (
	SecuritySoftware           = 0
	SecurityTrustedEnvironment = 1
	SecurityStrongBox          = 2
)

// VerifiedBootState из RootOfTrust (ТЗ: Verified(0) при REQUIRE_VERIFIED_BOOT).
const (
	BootVerified   = 0
	BootSelfSigned = 1
	BootUnverified = 2
	BootFailed     = 3
)

// KeyDescription — разобранное расширение аттестации.
type KeyDescription struct {
	AttestationVersion  int64
	AttestationSecLevel int64
	KeyMintVersion      int64
	KeyMintSecLevel     int64
	Challenge           []byte
	UniqueID            []byte
	HasRootOfTrust      bool
	DeviceLocked        bool
	VerifiedBootState   int64
	VerifiedBootKey     []byte
	AttestationAppID    []byte // DER AttestationApplicationId
	Packages            []string
	SignatureDigests    [][]byte // SHA-256 сертификатов подписи APK
}

// parseKeyDescription — достать и разобрать KeyDescription из листового
// сертификата. Первый (листовой) экземпляр расширения — единственный
// доверенный (дальнейшие могли быть добавлены атакующим).
func parseKeyDescription(leaf *x509.Certificate) (*KeyDescription, error) {
	for _, ext := range leaf.Extensions {
		if !ext.Id.Equal(attestationOID) {
			continue
		}
		root, _, err := parseDER(ext.Value)
		if err != nil {
			return nil, fmt.Errorf("key description: %w", err)
		}
		kd := &KeyDescription{}
		// SEQUENCE: version, securityLevel, keyMintVersion, keyMintSecLevel,
		// challenge, uniqueId, softwareEnforced, teeEnforced.
		idx := 0
		child := func() *derNode {
			if idx < len(root.children) {
				n := root.children[idx]
				idx++
				return n
			}
			return nil
		}
		if n := child(); n != nil {
			kd.AttestationVersion = asInt(n)
		}
		if n := child(); n != nil {
			kd.AttestationSecLevel = asInt(n)
		}
		if n := child(); n != nil {
			kd.KeyMintVersion = asInt(n)
		}
		if n := child(); n != nil {
			kd.KeyMintSecLevel = asInt(n)
		}
		if n := child(); n == nil || n.constructed {
			return nil, fmt.Errorf("%w: challenge", errDER)
		} else {
			kd.Challenge = n.value
		}
		if n := child(); n != nil && !n.constructed {
			kd.UniqueID = n.value
		}
		software, teeList := child(), child()
		// RootOfTrust ищем в teeEnforced (аппаратный источник истины); в
		// softwareEnforced его не бывает по спецификации.
		if teeList != nil {
			if rot := teeList.findContext(704); rot != nil {
				if inner := rot.firstChild(); inner != nil && len(inner.children) >= 3 {
					kd.HasRootOfTrust = true
					kd.VerifiedBootKey = inner.children[0].value
					kd.DeviceLocked = len(inner.children[1].value) > 0 && inner.children[1].value[0] != 0
					kd.VerifiedBootState = asInt(inner.children[2])
				}
			}
		}
		// [709] attestationApplicationId (EXPLICIT OCTET STRING); совместимость
		// со старыми цепочками: [601] applicationId — то же содержимое.
		// Ищем в ОБОИХ списках авторизаций (см. findAuthorizationTag: на
		// реальных устройствах [709] — в softwareEnforced, полевой баг CI #96).
		appID := findAuthorizationTag(software, teeList, 709)
		if appID == nil {
			appID = findAuthorizationTag(software, teeList, 601)
		}
		if appID != nil {
			if inner := appID.firstChild(); inner != nil {
				kd.AttestationAppID = inner.value
				parseAttestationAppID(kd, inner.value)
			}
		}
		return kd, nil
	}
	return nil, errors.New("tee: расширение Key Attestation не найдено")
}

// parseAttestationAppID — DER AttestationApplicationId: SEQUENCE из
// SET OF AttestationPackageInfo {UTF8String package, INTEGER version} и
// SET OF OCTET STRING (digests) либо SET OF SignatureReceipt (digest).
// Форматы различаются между версиями KeyMint — берём всё, что похоже
// на имя пакета и на 32-байтный digest.
func parseAttestationAppID(kd *KeyDescription, der []byte) {
	root, _, err := parseDER(der)
	if err != nil {
		return
	}
	root.walk(func(n *derNode) {
		if n.class != classUniversal || n.constructed {
			return
		}
		switch n.tag {
		case 12: // UTF8String — имя пакета
			if len(n.value) > 0 && len(n.value) < 256 {
				kd.Packages = append(kd.Packages, string(n.value))
			}
		case 4: // OCTET STRING — кандидат в digest подписи APK (SHA-256 = 32 байта)
			if len(n.value) == 32 {
				kd.SignatureDigests = append(kd.SignatureDigests, n.value)
			}
		}
	})
}

// asInt — INTEGER/ENUMERATED в int64 (примитив).
func asInt(n *derNode) int64 {
	if n == nil || len(n.value) == 0 || len(n.value) > 8 {
		return 0
	}
	var v int64
	for _, b := range n.value {
		v = v<<8 | int64(b)
	}
	// Знаковое расширение для отрицательных (ENUMERATED/INTEGER).
	if len(n.value) < 8 && n.value[0]&0x80 != 0 {
		v -= int64(1) << uint(8*len(n.value))
	}
	return v
}

// fingerprint — SHA256(SPKI DER) публичного ключа, hex (device_key_fp).
func fingerprint(pub any) string {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(der)
	return fmt.Sprintf("%x", h)
}

// verifySignature — ECDSA/SHA-256 подпись сообщения приватным ключом из
// AndroidKeyStore; публичный ключ — листовой сертификат цепочки.
// Keystore отдаёт DER-подпись ECDSA (asn1 INTEGER-пара).
func verifySignature(pub any, message []byte, sigB64 string) error {
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sig) == 0 {
		return errors.New("tee: подпись не декодируется")
	}
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("tee: публичный ключ не EC (ожидается EC P-256 из AndroidKeyStore)")
	}
	digest := sha256.Sum256(message)
	if !ecdsa.VerifyASN1(ecPub, digest[:], sig) {
		// Поддержать и raw-формат r||s (32+32 байта) на всякий случай:
		if len(sig) == 64 {
			r := new(big.Int).SetBytes(sig[:32])
			s := new(big.Int).SetBytes(sig[32:])
			if ecdsa.Verify(ecPub, digest[:], r, s) {
				return nil
			}
		}
		return errors.New("tee: подпись не соответствует ключу")
	}
	return nil
}
