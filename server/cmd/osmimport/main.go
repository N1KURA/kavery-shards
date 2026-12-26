// osmimport — разовый импорт OSM-данных района в PostGIS через Overpass API
// (предзаполнение кэша перед событием; основной путь — динамический osmfetch
// при сканах игроков, bbox строится вокруг GPS каждого игрока).
//
// Координаты передаются ТОЛЬКО аргументами командной строки оператора —
// в конфигах, коде и env фиксированных координат нет.
//
// Использование:
//
//        go run ./cmd/osmimport -lat 55.741 -lng 37.602 -radius 3000 \
//          -dsn "postgres://shards:…@127.0.0.1:5432/shards"
//        (-dsn можно не указывать, если задан DATABASE_URL)
package main

import (
        "context"
        "flag"
        "fmt"
        "log"
        "os"
        "strings"

        "shards/internal/model"
        "shards/internal/osmfetch"
        "shards/internal/store/pg"
)

func main() {
        lat := flag.Float64("lat", 0, "широта центра района (обязательно)")
        lng := flag.Float64("lng", 0, "долгота центра района (обязательно)")
        radius := flag.Float64("radius", osmfetch.FetchRadiusM, "радиус выгрузки, м (мин 1000)")
        dsn := flag.String("dsn", os.Getenv("DATABASE_URL"), "DSN PostgreSQL (или env DATABASE_URL)")
        urls := flag.String("url", "", "эндпоинты Overpass через запятую (пусто — встроенный список)")
        flag.Parse()

        if *dsn == "" {
                log.Fatal("нет DSN: задайте -dsn или DATABASE_URL")
        }
        if *lat == 0 && *lng == 0 {
                log.Fatal("укажите -lat и -lng центра района (координаты передаются только в аргументах оператора)")
        }
        st, err := pg.Open(*dsn, true)
        if err != nil {
                log.Fatalf("postgres: %v", err)
        }
        defer st.Close()

        var endpoints []string
        if *urls != "" {
                for _, part := range strings.Split(*urls, ",") {
                        if part = strings.TrimSpace(part); part != "" {
                                endpoints = append(endpoints, part)
                        }
                }
        }
        f := osmfetch.New(endpoints, st, 0)
        p := model.GeoPoint{Lat: *lat, Lng: *lng}
        if err := f.ImportRegion(context.Background(), p, *radius); err != nil {
                log.Fatalf("импорт: %v", err)
        }
        fmt.Println("OK: OSM-данные района залиты в PostGIS (osm_pedestrian_zones / osm_exclusions / osm_footways / osm_fetches)")
}
