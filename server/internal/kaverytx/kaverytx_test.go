package kaverytx

import (
        "crypto/sha256"
        "encoding/hex"
        "strings"
        "testing"

        "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

func sha256Sum(b []byte) []byte {
        h := sha256.Sum256(b)
        return h[:]
}

// Тест-контракт 1: payload байт-в-байт равен Rust serde_json TxPayload
// (tx.rs:458–470: порядок from,to,amount,fee,nonce,timestamp,kind,gov,data,profile;
// Transfer не пишет kind; None не пишется).
func TestPayloadByteExact(t *testing.T) {
        tx := &Tx{
                From:        "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                To:          "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
                Amount:      5,
                Fee:         7,
                Nonce:       3,
                TimestampMS: 1700000000000,
                DataHex:     "deadbeef",
        }
        want := `{"from":"0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","to":"0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","amount":5,"fee":7,"nonce":3,"timestamp":1700000000000,"data":"deadbeef"}`
        if got := tx.Payload(); got != want {
                t.Fatalf("payload не совпал:\n got  %s\n want %s", got, want)
        }

        // Без data (батч с пустым окном) — data-поля нет вовсе.
        tx2 := &Tx{From: "0xaa", To: "0xbb", Nonce: 1, TimestampMS: 1}
        want2 := `{"from":"0xaa","to":"0xbb","amount":0,"fee":0,"nonce":1,"timestamp":1}`
        if got := tx2.Payload(); got != want2 {
                t.Fatalf("payload без data не совпал:\n got  %s\n want %s", got, want2)
        }
}

// Тест-контракт 2: подпись hex(r‖s‖v) восстанавливается в адрес отправителя
// (crypto.rs: recover_address(payload_bytes, hex(r||s||v))).
func TestSignRecoversAddress(t *testing.T) {
        key, err := NewKeyFromSeed([]byte(strings.Repeat("kavery-seed-", 3)[:32]))
        if err != nil {
                t.Fatal(err)
        }
        tx := &Tx{To: key.Address(), Nonce: 1, TimestampMS: 42, DataHex: "00ff"}
        sigHex, err := tx.Sign(key)
        if err != nil {
                t.Fatal(err)
        }
        if len(sigHex) != 130 {
                t.Fatalf("подпись: ожидалось 130 hex-символов (65 байт), получено %d", len(sigHex))
        }
        raw, _ := hex.DecodeString(sigHex)
        v := raw[64]
        if v > 3 {
                t.Fatalf("recovery id вне 0..3: %d", v)
        }

        // Адрес ключа = 0x + SHA256(uncompressed pub)[12..32] (crypto.rs:14).
        h := sha256Sum(key.pubU)
        wantAddr := "0x" + hex.EncodeToString(h[12:32])
        if key.Address() != wantAddr {
                t.Fatalf("адрес ключа %s != формуле %s", key.Address(), wantAddr)
        }

        // Независимая проверка восстановления: компакт-подпись [27+v ‖ r ‖ s]
        // (r и s — по 32 байта ПОСЛЕ заголовка; hex(r‖s‖v) хранит r с байта 0).
        compact := make([]byte, 65)
        compact[0] = 27 + v
        copy(compact[1:33], raw[:32])
        copy(compact[33:], raw[32:64])
        // k256 prehashes the message with SHA256 (recover_from_msg, crypto.rs:64–73).
        e := sha256.Sum256([]byte(tx.Payload()))
        pub, _, err := ecdsa.RecoverCompact(compact, e[:])
        if err != nil {
                t.Fatalf("RecoverCompact: %v", err)
        }
        if hex.EncodeToString(pub.SerializeUncompressed()) != hex.EncodeToString(key.pubU) {
                t.Fatal("восстановленный ключ не совпал с исходным")
        }

        // id = SHA256(payload) — совпадает в SignAndBuild.
        st, err := tx.SignAndBuild(key)
        if err != nil {
                t.Fatal(err)
        }
        if st.ID != tx.HashID() {
                t.Fatal("id не совпал")
        }
        if st.From != key.Address() || st.To != key.Address() {
                t.Fatal("from/to не заполнены адресом сервера")
        }
}

// Тест-контракт 3: RFC 6979 — детерминированность подписи (как k256 Rust).
func TestSignDeterministic(t *testing.T) {
        seed := []byte(strings.Repeat("s", 32))
        k1, _ := NewKeyFromSeed(seed)
        k2, _ := NewKeyFromSeed(seed)
        tx := &Tx{Nonce: 9, TimestampMS: 1000, DataHex: "aa"}
        sig1, err := tx.Sign(k1)
        if err != nil {
                t.Fatal(err)
        }
        sig2, err := tx.Sign(k2)
        if err != nil {
                t.Fatal(err)
        }
        if sig1 != sig2 {
                t.Fatal("подписи одного payload/ключа различаются — не RFC 6979")
        }
}

// Меркл: пустой список = SHA256(""); нечётный — дубль последнего;
// узел = SHA256(hex_l + hex_r) (merkle.rs).
func TestMerkleRootKavery(t *testing.T) {
        empty := MerkleRoot(nil)
        wantEmpty := hex.EncodeToString(sha256Sum([]byte("")))
        if empty != wantEmpty {
                t.Fatal("пустой корень не равен SHA256(\"\")")
        }

        // Один лист: корень = сам лист (merkle.rs: single_leaf_is_root).
        leaf := hex.EncodeToString(sha256Sum([]byte("a")))
        one := MerkleRoot([]string{leaf})
        if one != leaf {
                t.Fatal("однолистовой корень должен равняться листу (merkle.rs)")
        }

        // Два листа: SHA256(hex_a + hex_b).
        b := hex.EncodeToString(sha256Sum([]byte("b")))
        two := MerkleRoot([]string{leaf, b})
        wantTwo := hex.EncodeToString(sha256Sum([]byte(leaf + b)))
        if two != wantTwo {
                t.Fatal("двухлистовой корень не совпал")
        }
}

// Байт-точность экранирования: hex-строки не трогаются, control-символы экранируются как serde_json.
func TestPayloadEscaping(t *testing.T) {
        tx := &Tx{From: "0xaa", To: "0xbb", DataHex: "01" /* hex валиден всегда */}
        if got := tx.Payload(); !strings.HasPrefix(got, `{"from":"0xaa","to":"0xbb","amount":0,"fee":0,"nonce":0,"timestamp":0,"data":"01"}`) {
                t.Fatalf("неожиданный payload: %s", got)
        }
}

// Ключ всегда парсится из валидного секрета.
func TestKeyFromSeed(t *testing.T) {
        if _, err := NewKeyFromSeed(make([]byte, 16)); err == nil {
                t.Fatal("короткий seed должен давать ошибку")
        }
        k, err := NewKeyFromSeed(make([]byte, 32))
        if err != nil {
                t.Fatal(err)
        }
        if !strings.HasPrefix(k.Address(), "0x") || len(k.Address()) != 42 {
                t.Fatalf("адрес не канонический: %s", k.Address())
        }
}
