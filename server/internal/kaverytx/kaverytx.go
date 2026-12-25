// Package kaverytx — построение и подписание транзакций Kavery 1.5.11.x.
//
// Контракт сверен с исходниками kavery-1.5.11.12 (desktop, src/tx.rs):
//   - payload: serde_json компактная строка полей TxPayload В ПОРЯДКЕ
//     ОБЪЯВЛЕНИЯ (tx.rs:458–470): from, to, amount, fee, nonce, timestamp,
//     kind, gov, data, profile; kind не пишется для Transfer (is_default_kind),
//     None-опции не пишутся (skip_serializing_if).
//   - id = hex(SHA256(payload_bytes)) (tx.rs:484–486).
//   - подпись = hex(r‖s‖v), 65 байт, v — recovery id в ПОСЛЕДНЕМ байте;
//     адрес из подписи = 0x + SHA256(uncompressed_sec1_pubkey)[12..32]
//     (crypto.rs:1–28, RFC 6979).
//   - проверка Transfer (tx.rs:508–544): адрес канонический, подпись
//     восстанавливается в from, id совпадает, fee ≥ transfer_min_fee(amount)
//     (дефолт: порог 0 + 0 bp → fee=0 допустим).
//   - apply_tx (state.rs:25–73): самоперевод списывает только fee →
//     self-Transfer с amount=0, fee=0 валиден при нулевом балансе.
//     Этим пользуется батч-фиксация MVP-1 (ТЗ v1.1, раздел 3.7).
package kaverytx

import (
        "crypto/sha256"
        "encoding/hex"
        "errors"
        "fmt"
        "strings"

        secp256k1 "github.com/decred/dcrd/dcrec/secp256k1/v4"
        "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

// Key — приватный ключ secp256k1 (32 байта секрета, RFC 6979 при подписи).
type Key struct {
        priv *secp256k1.PrivateKey
        pubU []byte // несжатый SEC1: 0x04 ‖ x ‖ y (65 байт)
}

// NewKeyFromSeed — ключ из 32-байтного секрета (hex или raw).
func NewKeyFromSeed(seed []byte) (*Key, error) {
        if len(seed) != 32 {
                return nil, fmt.Errorf("seed должен быть 32 байта, получено %d", len(seed))
        }
        priv := secp256k1.PrivKeyFromBytes(seed)
        return &Key{priv: priv, pubU: priv.PubKey().SerializeUncompressed()}, nil
}

// Address — адрес в формате Kavery: 0x + хвост SHA-256(pubkey)[12..32].
func (k *Key) Address() string {
        h := sha256.Sum256(k.pubU)
        return "0x" + hex.EncodeToString(h[12:32])
}

// PubKeyUncompressedHex — hex несжатого публичного ключа (для чат-конвертов).
func (k *Key) PubKeyUncompressedHex() string { return hex.EncodeToString(k.pubU) }

// Tx — транзакция Transfer с опциональным data (батч-фиксация MVP-1).
type Tx struct {
        From        string
        To          string
        Amount      uint64
        Fee         uint64
        Nonce       uint64
        TimestampMS uint64
        DataHex     string // hex-строка (без 0x), как в Rust Option<String>
}

// Payload — каноническая строка payload (байт-точное соответствие Rust serde).
// Порядок полей фиксирован порядком объявления TxPayload в tx.rs.
func (t *Tx) Payload() string {
        var b strings.Builder
        b.WriteString(`{"from":`)
        writeJSONString(&b, t.From)
        b.WriteString(`,"to":`)
        writeJSONString(&b, t.To)
        fmt.Fprintf(&b, `,"amount":%d,"fee":%d,"nonce":%d,"timestamp":%d`, t.Amount, t.Fee, t.Nonce, t.TimestampMS)
        // kind: skip_serializing_if = "is_default_kind" — Transfer не пишется.
        // gov: skip_serializing_if = "Option::is_none" — не пишется (не используется в MVP-1).
        if t.DataHex != "" {
                b.WriteString(`,"data":`)
                writeJSONString(&b, t.DataHex)
        }
        // profile: skip_serializing_if = "Option::is_none" — не пишется.
        b.WriteString("}")
        return b.String()
}

// HashID — id транзакции = hex(SHA256(payload)).
func (t *Tx) HashID() string {
        h := sha256.Sum256([]byte(t.Payload()))
        return hex.EncodeToString(h[:])
}

// Sign — подпись payload-байтов: hex(r‖s‖v), 65 байт, v = recovery id.
// Семантика k256 (crypto.rs): sign_recoverable/recover_from_msg внутренне
// ПРЕДХЕШИРУЮТ сообщение SHA256 → ECDSA вычисляется от e = SHA256(payload),
// а не от сырых байтов. Проверено live-узлом 1.5.11.12 (crypto.rs:55–73).
func (t *Tx) Sign(key *Key) (string, error) {
        payload := []byte(t.Payload())
        e := sha256.Sum256(payload)
        sig := ecdsa.Sign(key.priv, e[:])
        r, s := sig.R(), sig.S() // secp256k1.ModNScalar (значения)
        if r.IsZero() || s.IsZero() {
                return "", errors.New("вырожденная подпись")
        }
        // Нормализация low-s: если s > N/2, отражаем (parity recovery id инвертируется).
        flipped := false
        if s.IsOverHalfOrder() {
                s = *s.Negate()
                flipped = true
        }
        var rb, sb [32]byte
        r.PutBytes(&rb)
        s.PutBytes(&sb)

        // Recovery id: перебор кандидатов и сверка восстановленного ключа.
        compact := make([]byte, 65)
        copy(compact[1:], rb[:])
        copy(compact[33:], sb[:])
        want := key.pubU
        var v byte
        found := false
        for cand := byte(0); cand < 4; cand++ {
                c := cand
                if flipped {
                        c ^= 1
                }
                compact[0] = 27 + c
                pub, _, err := ecdsa.RecoverCompact(compact, e[:])
                if err != nil {
                        continue
                }
                if string(pub.SerializeUncompressed()) == string(want) {
                        v = c
                        found = true
                        break
                }
        }
        if !found {
                return "", errors.New("recovery id не найден (подпись не восстанавливается в ключ)")
        }
        out := make([]byte, 65)
        copy(out, rb[:])
        copy(out[32:], sb[:])
        out[64] = v
        return hex.EncodeToString(out), nil
}

// SignedTx — готовая к POST /api/tx форма (serde Transaction Rust-узла).
type SignedTx struct {
        ID        string `json:"id"`
        From      string `json:"from"`
        To        string `json:"to"`
        Amount    uint64 `json:"amount"`
        Fee       uint64 `json:"fee"`
        Nonce     uint64 `json:"nonce"`
        Timestamp uint64 `json:"timestamp"`
        Signature string `json:"signature"`
        Data      string `json:"data,omitempty"`
}

// SignAndBuild — полный цикл: payload → id → подпись → JSON тела запроса.
// ВАЖНО: from подставляется ДО подписи — payload включает from, и узел
// восстанавливает подпись над payload'ом с этим адресом
// (live-проверка узлом 1.5.11.12 поймала обратный порядок).
func (t *Tx) SignAndBuild(key *Key) (*SignedTx, error) {
        if t.From == "" {
                t.From = key.Address()
        }
        if t.To == "" {
                t.To = key.Address() // самоперевод по умолчанию (батч MVP-1)
        }
        sigHex, err := t.Sign(key)
        if err != nil {
                return nil, err
        }
        return &SignedTx{
                ID:        t.HashID(),
                From:      t.From,
                To:        t.To,
                Amount:    t.Amount,
                Fee:       t.Fee,
                Nonce:     t.Nonce,
                Timestamp: t.TimestampMS,
                Signature: sigHex,
                Data:      t.DataHex,
        }, nil
}

// writeJSONString — экранирование как serde_json: ", \, управляющие символы;
// не-ASCII остаётся UTF-8 без \u-эскейпа. Для hex-полей и адресов строка
// сводится к простому обрамлению, но функция полная — на случай расширения.
func writeJSONString(b *strings.Builder, s string) {
        b.WriteByte('"')
        for _, r := range s {
                switch r {
                case '"':
                        b.WriteString(`\"`)
                case '\\':
                        b.WriteString(`\\`)
                case '\n':
                        b.WriteString(`\n`)
                case '\r':
                        b.WriteString(`\r`)
                case '\t':
                        b.WriteString(`\t`)
                case '\b':
                        b.WriteString(`\b`)
                case '\f':
                        b.WriteString(`\f`)
                default:
                        if r < 0x20 {
                                fmt.Fprintf(b, `\u%04x`, r)
                        } else {
                                b.WriteRune(r)
                        }
                }
        }
        b.WriteByte('"')
}

// MerkleRoot — Меркл-корень в формате merkle.rs Kavery: узел =
// SHA256(hex_l + hex_r как UTF-8-строка); нечётный список — дубль последнего;
// пусто = SHA256(""). Возвращает hex корня.
func MerkleRoot(leafHexes []string) string {
        if len(leafHexes) == 0 {
                h := sha256.Sum256([]byte(""))
                return hex.EncodeToString(h[:])
        }
        level := make([]string, len(leafHexes))
        copy(level, leafHexes)
        for len(level) > 1 {
                if len(level)%2 == 1 {
                        level = append(level, level[len(level)-1])
                }
                next := make([]string, 0, len(level)/2)
                for i := 0; i < len(level); i += 2 {
                        h := sha256.Sum256([]byte(level[i] + level[i+1]))
                        next = append(next, hex.EncodeToString(h[:]))
                }
                level = next
        }
        return level[0]
}
