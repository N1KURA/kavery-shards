// kavery-keygen — генератор/проверка ключей сервера Shards.
// SERVER_KEY_HEX (32 байта hex) → печатает адрес в цепи Kavery.
// Без аргументов — генерирует новый seed и печатает ОБА значения
// (сохраните их: SERVER_KEY_HEX будет использоваться сервером).
// Аргумент "payout" — пара для выплат игрокам: PAYOUT_KEY_HEX/PAYOUT_ADDR
// (отдельный ключ, НЕ тот же, что для батчей).
package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"shards/internal/kaverytx"
)

func main() {
	arg := strings.TrimSpace(strings.Join(os.Args[1:], ""))
	// SERVER_* — батчи (SERVER_KEY_HEX); PAYOUT_* — выплаты игрокам.
	prefix := "SERVER"
	if strings.EqualFold(arg, "payout") {
		prefix = "PAYOUT"
		arg = ""
	}
	var k *kaverytx.Key
	if arg == "" {
		seed := make([]byte, 32)
		if _, err := rand.Read(seed); err != nil {
			panic(err)
		}
		k, _ = kaverytx.NewKeyFromSeed(seed)
		fmt.Printf("%s_KEY_HEX=%s\n", prefix, hex.EncodeToString(seed))
	} else {
		seed, err := hex.DecodeString(arg)
		if err != nil || len(seed) != 32 {
			fmt.Fprintln(os.Stderr, "ожидается 32 байта hex (64 символа)")
			os.Exit(1)
		}
		k, _ = kaverytx.NewKeyFromSeed(seed)
	}
	fmt.Printf("%s_ADDR=%s\n", prefix, k.Address())
	fmt.Printf("%s_PUBKEY=%s\n", prefix, k.PubKeyUncompressedHex())
}
