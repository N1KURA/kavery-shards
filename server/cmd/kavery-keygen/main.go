// kavery-keygen — генератор/проверка ключа сервера Shards.
// SERVER_KEY_HEX (32 байта hex) → печатает адрес в цепи Kavery.
// Без аргументов — генерирует новый seed и печатает ОБА значения
// (сохраните их: SERVER_KEY_HEX будет использоваться сервером).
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
        var k *kaverytx.Key
        if arg == "" {
                seed := make([]byte, 32)
                if _, err := rand.Read(seed); err != nil {
                        panic(err)
                }
                k, _ = kaverytx.NewKeyFromSeed(seed)
                fmt.Printf("SERVER_KEY_HEX=%s\n", hex.EncodeToString(seed))
        } else {
                seed, err := hex.DecodeString(arg)
                if err != nil || len(seed) != 32 {
                        fmt.Fprintln(os.Stderr, "ожидается 32 байта hex (64 символа)")
                        os.Exit(1)
                }
                k, _ = kaverytx.NewKeyFromSeed(seed)
        }
        fmt.Printf("SERVER_ADDR=%s\n", k.Address())
        fmt.Printf("PUBKEY=%s\n", k.PubKeyUncompressedHex())
}
