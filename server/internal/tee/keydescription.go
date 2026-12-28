package tee

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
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
	AttestationAppID    []byte   // DER AttestationApplicationId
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
		// Ищем в ОБОИХ списках авторизаций (findAuthorizationTagLoc: реальное
		// размещение [709] различается между устройствами/версиями KeyMint).
		appID, appIDWhere := findAuthorizationTagLoc(software, teeList, 709)
		appIDTag := "709"
		if appID == nil {
			appID, appIDWhere = findAuthorizationTagLoc(software, teeList, 601)
			appIDTag = "601"
		}
		if appID == nil {
			log.Printf("[tee] attestation: теги 709/601 не найдены ни в softwareEnforced, ни в teeEnforced — пакеты из аттестации недоступны")
		} else {
			// Обёртка тега: EXPLICIT OCTET STRING (стандарт KeyMint), implicit
			// primitive или EXPLICIT SEQUENCE — принимаем все формы
			// (attestationAppIDBytes); DER внутри OCTET STRING — сам
			// AttestationApplicationId.
			aidDER := attestationAppIDBytes(appID)
			kd.AttestationAppID = aidDER
			if aid, _, aerr := parseDER(aidDER); aerr == nil {
				parseAttestationAppID(kd, aid)
			}
			// Полевой диагноз (CI #103: Packages=[] на живом телефоне):
			// если пакет не распознан — сырой hex тега 709 в лог сервера
			// для разбора кодировки конкретного устройства.
			if len(kd.Packages) == 0 {
				log.Printf("[tee] attestation: [%s] (%s) найден, но пакеты не распознаны — raw hex: %s; aid_der hex: %s",
					appIDTag, appIDWhere, hex.EncodeToString(appID.value), hex.EncodeToString(aidDER))
			}
		}
		return kd, nil
	}
	return nil, errors.New("tee: расширение Key Attestation не найдено")
}

// parseAttestationAppID — DER AttestationApplicationId строго по
// ASN.1-модуле KeyMint/Keymaster:
//
//	AttestationApplicationId ::= SEQUENCE {
//	    package_infos      SET OF AttestationPackageInfo,
//	    signature_digests  SET OF OCTET_STRING,
//	}
//	AttestationPackageInfo ::= SEQUENCE {
//	    package_name  OCTET_STRING,   -- тег 4, НЕ UTF8String!
//	    version       INTEGER,
//	}
//
// Полевой баг CI #103 (APK #103, 4de2aa0): package_name кодируется
// OCTET_STRING (тег 4); старый парсер собирал имена только из UTF8String
// (тег 12), а OCTET_STRING трактовал как digest только при ровно 32 байтах
// — имя пакета выпадало, на живом телефоне Packages был пуст →
// 403 apk_package_mismatch «в аттестации устройства: []».
// Разбор структурный: имя пакета любой длины попадает в Packages и никогда
// не путается с digest'ами (digest — только примитивы-прямые дети SET'ов).
// Толерантность: UTF8String/PrintableString/IA5String в package_name,
// порядок package_infos/signature_digests не фиксируется; при нестандартной
// кодировке — fallback на печатные строки поддерева.
func parseAttestationAppID(kd *KeyDescription, root *derNode) {
	if root == nil {
		return
	}
	// 1) package_infos: SEQUENCE с примитивом «имя пакета» (+ INTEGER-версия
	//    по модуле). Имя принимаем из OCTET_STRING (стандарт Keystore) или
	//    из строковых типов старых/экзотических кодировщиков; без версии в
	//    SEQUENCE принимаем только печатное имя (чтобы 32-байтовые digest'ы
	//    из SEQUENCE OF OCTET_STRING не становились «пакетами»).
	root.walk(func(n *derNode) {
		if !n.constructed || n.class != classUniversal || n.tag != 16 {
			return
		}
		var name []byte
		hasVersion := false
		for _, f := range n.children {
			if f.class != classUniversal || f.constructed {
				continue
			}
			switch f.tag {
			case 4, 12, 19, 22: // OCTET_STRING / UTF8String / PrintableString / IA5String
				if len(name) == 0 && len(f.value) > 0 && len(f.value) <= 255 {
					name = f.value
				}
			case 2: // INTEGER version
				hasVersion = true
			}
		}
		if len(name) > 0 && (hasVersion || isPrintableASCII(name)) {
			kd.Packages = append(kd.Packages, string(name))
		}
	})
	// 2) signature_digests: OCTET_STRING'ы — примитивы-ПРЯМЫЕ дети SET'ов
	//    (внутри AttestationPackageInfo OCTET_STRING — имя, не digest).
	root.walk(func(n *derNode) {
		if !n.constructed || n.class != classUniversal || n.tag != 17 {
			return
		}
		for _, it := range n.children {
			if it.class == classUniversal && !it.constructed && it.tag == 4 {
				kd.SignatureDigests = append(kd.SignatureDigests, it.value)
			}
		}
	})
	// 3) Fallback для нестандартных кодировок (структурный разбор имён не
	//    нашёл): печатные строки из OCTET/UTF8/Printable/IA5-примитивов —
	//    кандидаты в пакеты; 32 случайных байта digest'а печатными не бывают.
	if len(kd.Packages) == 0 {
		root.walk(func(n *derNode) {
			if n.class != classUniversal || n.constructed {
				return
			}
			if (n.tag == 4 || n.tag == 12 || n.tag == 19 || n.tag == 22) &&
				len(n.value) > 0 && len(n.value) <= 255 && isPrintableASCII(n.value) {
				kd.Packages = append(kd.Packages, string(n.value))
			}
		})
	}
}

// attestationAppIDBytes — извлечь DER AttestationApplicationId из узла
// контекстного тега [709]/[601]. Спецификация KeyMint: [709] EXPLICIT OCTET
// STRING (DER AttestationApplicationId внутри OCTET STRING). Терпимость:
// implicit primitive (значение узла — DER напрямую) и нестандартная
// EXPLICIT SEQUENCE (узел-обёртка уже содержит SEQUENCE).
func attestationAppIDBytes(node *derNode) []byte {
	if node == nil {
		return nil
	}
	if !node.constructed {
		return node.value // implicit [709]: содержимое узла — DER
	}
	inner := node.firstChild()
	if inner == nil {
		return nil
	}
	if inner.class == classUniversal && inner.constructed && inner.tag == 16 {
		return derTLVBytes(0x30, inner.value) // EXPLICIT SEQUENCE — пересобрать TLV
	}
	return inner.value // EXPLICIT OCTET STRING: содержимое — DER
}

// isPrintableASCII — печатный ASCII (имена пакетов Android: [A-Za-z0-9._]).
func isPrintableASCII(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c > 0x7E {
			return false
		}
	}
	return true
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

// Варианты принятой подписи (результат verifySignature).
const (
	// SigVariantStandard — ECDSA(SHA256(message)): «SHA256withECDSA» над
	// байтами сообщения (текущий клиент, стандартная семантика).
	SigVariantStandard = ""
	// SigVariantDoubleHash — ECDSA(SHA256(SHA256(message))): старые APK
	// (полевой баг CI #104: sig.update(sha256(msg)) + «SHA256withECDSA» →
	// Keystore хешировал вход ВТОРОЙ раз). Принимается для совместимости
	// с уже установленными сборками: тот же TEE-ключ, тот же одноразовый
	// challenge, тот же payload — отличается только порядок хеширования,
	// доказательство владения ключом и привязка к challenge не ослаблены.
	SigVariantDoubleHash = "double-hash"
)

// verifySignature — ECDSA-подпись сообщения приватным ключом из
// AndroidKeyStore; публичный ключ — листовой сертификат цепочки.
// Keystore отдаёт DER-подпись ECDSA (asn1 INTEGER-пара); поддерживается и
// raw-формат r||s (32+32 байта). Возвращает вариант принятой подписи
// (SigVariantStandard / SigVariantDoubleHash) или ошибку с причиной.
func verifySignature(pub any, message []byte, sigB64 string) (string, error) {
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sig) == 0 {
		return "", errors.New("tee: подпись не декодируется")
	}
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return "", errors.New("tee: публичный ключ не EC (ожидается EC P-256 из AndroidKeyStore)")
	}
	rawOK := func(d []byte) bool {
		if len(sig) != 64 {
			return false
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(ecPub, d, r, s)
	}
	digest := sha256.Sum256(message)
	if ecdsa.VerifyASN1(ecPub, digest[:], sig) || rawOK(digest[:]) {
		return SigVariantStandard, nil
	}
	// Двойной SHA-256 — подпись сборок с полевым багом CI #104 (см.
	// SigVariantDoubleHash). Не ослабление: ключ/challenge/payload те же.
	digest2 := sha256.Sum256(digest[:])
	if ecdsa.VerifyASN1(ecPub, digest2[:], sig) || rawOK(digest2[:]) {
		return SigVariantDoubleHash, nil
	}
	return "", errors.New("tee: подпись не соответствует ключу (ни SHA256(msg), ни SHA256(SHA256(msg)), DER ни raw r||s)")
}
