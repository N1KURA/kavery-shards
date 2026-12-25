// kavery-shards — серверный контур MVP-1 (ТЗ v1.1).
// Запуск: см. README.md в корне пакета.
package main

import (
        "context"
        "crypto/rand"
        "encoding/hex"
        "fmt"
        "log"
        "net/http"
        "os"
        "os/signal"
        "strconv"
        "strings"
        "syscall"
        "time"

        "shards/internal/api"
        "shards/internal/attestation"
        "shards/internal/auth"
        "shards/internal/batcher"
        "shards/internal/cache"
        "shards/internal/chainclient"
        "shards/internal/kaverytx"
        "shards/internal/model"
        "shards/internal/spawn"
        "shards/internal/store"
        "shards/internal/store/mem"
        "shards/internal/store/pg"
        "shards/internal/ws"
)

func main() {
        cfg := loadConfig()
        log.Printf("[shards] MVP-1 запуск: порт=%s store=%s cache=%s награда=%d нит",
                cfg.port, cfg.storeMode, cfg.cacheMode, cfg.rewardNit)

        // ── Store ──
        var st store.Store
        switch cfg.storeMode {
        case "postgres":
                var err error
                st, err = pg.Open(cfg.databaseURL, cfg.migrate)
                if err != nil {
                        log.Fatalf("postgres: %v", err)
                }
                log.Printf("[shards] PostgreSQL подключён (PostGIS)")
        default:
                st = mem.New()
                log.Printf("[shards] STORE=memory — данные живут до рестарта (dev/пилот без БД)")
        }
        defer st.Close()

        // ── Cache ──
        var cc store.Cache
        switch cfg.cacheMode {
        case "redis":
                var err error
                cc, err = cache.NewRedis(cfg.redisAddr)
                if err != nil {
                        log.Fatalf("redis: %v", err)
                }
                log.Printf("[shards] Redis подключён: %s", cfg.redisAddr)
        default:
                cc = cache.NewMem()
                log.Printf("[shards] CACHE=memory — nullifier/rate limit в памяти процесса")
        }
        defer cc.Close()

        // ── Auth Service (ТЗ 3.3) ──
        authSvc, err := auth.NewService(st, auth.BasicVerifier{}, cfg.jwtSecret)
        if err != nil {
                log.Fatalf("auth: %v", err)
        }

        // ── WebSocket-хаб (ТЗ 3.6) ──
        hub := ws.NewHub(authSvc.ParseAccess)

        // ── Ключ сервера Shards (ТЗ 3.7: отдельный адрес, НЕ валидаторский) ──
        key, err := loadServerKey(cfg.serverKeyHex)
        if err != nil {
                log.Fatalf("ключ сервера: %v", err)
        }
        log.Printf("[shards] адрес сервера в цепи: %s", key.Address())

        // ── Chain Client (два узла, ТЗ 3.7) ──
        var chain *chainclient.Client
        if len(cfg.kaveryNodes) > 0 {
                chain, err = chainclient.NewClient(cfg.kaveryNodes, key)
                if err != nil {
                        log.Fatalf("chain client: %v", err)
                }
                log.Printf("[shards] узлы Kavery: %s", nodeNames(cfg.kaveryNodes))
        } else {
                log.Printf("[shards] KAVERY_NODES не задан — батч-фиксация отключена (только PostgreSQL)")
        }

        // ── OSM-источник (ТЗ 1.2, 3.1, 13): в pg-режиме — PostGIS-запросы к
        // osm_* таблицам (scripts/osm_import.sh); в memory — демо-парк OSM_DEMO_CENTER.
        var osm spawn.OSMSource
        if pgStore, ok := st.(*pg.Store); ok {
                osm = pg.NewOSMSource(pgStore)
                log.Printf("[shards] OSM-фильтр: PostGIS (osm_pedestrian_zones / osm_exclusions / osm_footways)")
        } else {
                osm = osmSource(cfg.osmDemoCenter)
                if cfg.osmDemoCenter != "" {
                        log.Printf("[shards] OSM-фильтр: демо-парк вокруг %s (STORE=memory)", cfg.osmDemoCenter)
                } else {
                        log.Printf("[shards] OSM-фильтр: пуст (спавны отключены — критерий ТЗ 13)")
                }
        }

        // ── Сервисы ──
        spawner := spawn.NewService(st, cc, osm, st.Zones, api.NewUUID, cfg.rewardNit, cfg.partnerMult)
        attSvc := attestation.NewService(st, cc, attestation.DeviceVerifier(auth.BasicVerifier{}), hub, api.NewUUID)

        metrics := &api.Metrics{}
        deps := &api.Deps{
                Auth:    authSvc,
                Spawner: spawner,
                Att:     attSvc,
                Hub:     hub,
                Store:   st,
                Batches: func(limit int) (any, error) { return st.Batches(limit) },
                Metrics: metrics,
                Tracker: api.NewIPTracker(),
        }

        // ── Batcher (ТЗ 3.7: раз в минуту) ──
        ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
        defer stop()
        if chain != nil {
                b := batcher.New(st, chain, hub, cfg.batchInterval, cfg.batchMax)
                go b.Run(ctx)
        }

        // ── Фоновые задачи ──
        go expireLoop(ctx, st, time.Minute)

        srv := &http.Server{
                Addr:              ":" + cfg.port,
                Handler:           deps.Handler(),
                ReadHeaderTimeout: 10 * time.Second,
        }
        go func() {
                <-ctx.Done()
                shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
                defer cancel()
                _ = srv.Shutdown(shCtx)
        }()

        log.Printf("[shards] HTTP готов: /health /metrics /ws /api/v1/*")
        if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
                log.Fatalf("http: %v", err)
        }
        log.Printf("[shards] останов")
}

// ── конфигурация ──

type config struct {
        port          string
        storeMode     string
        databaseURL   string
        migrate       bool
        cacheMode     string
        redisAddr     string
        jwtSecret     string
        serverKeyHex  string
        kaveryNodes   []chainclient.NodeConfig
        batchInterval time.Duration
        batchMax      int
        rewardNit     int64
        partnerMult   float64
        osmDemoCenter string
}

func loadConfig() config {
        c := config{
                port:          env("SHARDS_PORT", "8080"),
                storeMode:     strings.ToLower(env("STORE", "memory")),
                databaseURL:   env("DATABASE_URL", ""),
                migrate:       env("MIGRATE", "true") == "true",
                cacheMode:     strings.ToLower(env("CACHE", "memory")),
                redisAddr:     env("REDIS_ADDR", "localhost:6379"),
                jwtSecret:     env("JWT_SECRET", ""),
                serverKeyHex:  env("SERVER_KEY_HEX", ""),
                rewardNit:     int64(atoiDefault(env("REWARD_NIT", "1000000"), 1000000)),
                partnerMult:   atofDefault(env("PARTNER_MULT", "3.0"), 3.0),
                batchInterval: time.Minute,
                batchMax:      atoiDefault(env("BATCH_MAX", "200"), 200),
                osmDemoCenter: env("OSM_DEMO_CENTER", ""),
        }
        if v := env("BATCH_INTERVAL", "1m"); v != "" {
                if d, err := time.ParseDuration(v); err == nil && d > time.Second {
                        c.batchInterval = d
                }
        }
        for _, part := range strings.Split(env("KAVERY_NODES", ""), ",") {
                part = strings.TrimSpace(part)
                if part == "" {
                        continue
                }
                kv := strings.SplitN(part, "=", 2)
                name, url := fmt.Sprintf("node%d", len(c.kaveryNodes)+1), kv[0]
                if len(kv) == 2 {
                        name, url = kv[0], kv[1]
                }
                c.kaveryNodes = append(c.kaveryNodes, chainclient.NodeConfig{Name: name, URL: url})
        }
        return c
}

func env(key, def string) string {
        if v := os.Getenv(key); v != "" {
                return v
        }
        return def
}

func atoiDefault(s string, def int) int {
        v, err := strconv.Atoi(s)
        if err != nil {
                return def
        }
        return v
}

func atofDefault(s string, def float64) float64 {
        v, err := strconv.ParseFloat(s, 64)
        if err != nil {
                return def
        }
        return v
}

// loadServerKey — SERVER_KEY_HEX (32 байта hex) или эфемерный ключ.
func loadServerKey(hexKey string) (*kaverytx.Key, error) {
        if hexKey == "" {
                // Эфемерный ключ: годен для пилота без фиксации; в проде
                // SERVER_KEY_HEX обязателен (адрес сервера должен сохраняться,
                // иначе аккаунт в цепи каждый раз новый).
                var seed [32]byte
                if _, err := rand.Read(seed[:]); err != nil {
                        return nil, err
                }
                k, err := kaverytx.NewKeyFromSeed(seed[:])
                if err != nil {
                        return nil, err
                }
                log.Printf("[shards] ВНИМАНИЕ: SERVER_KEY_HEX не задан — сгенерирован эфемерный ключ %s", k.Address())
                return k, nil
        }
        seed, err := hex.DecodeString(strings.TrimSpace(hexKey))
        if err != nil || len(seed) != 32 {
                return nil, fmt.Errorf("SERVER_KEY_HEX: ожидается 32 байта hex, получено %d", len(seed))
        }
        return kaverytx.NewKeyFromSeed(seed)
}

// osmSource — источник OSM-данных. Dev/пилот: OSMChecker со «демо-парком»
// вокруг центра OSM_DEMO_CENTER="lat,lng" (квадрат ~1 км); прод: pg-слой
// с PostGIS-запросами к osm_* таблицам (см. scripts/osm_import.sh).
func osmSource(demoCenter string) spawn.OSMSource {
        osm := &spawn.OSMChecker{}
        if demoCenter == "" {
                return osm
        }
        parts := strings.Split(demoCenter, ",")
        if len(parts) != 2 {
                return osm
        }
        lat, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
        lng, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
        if err1 != nil || err2 != nil {
                return osm
        }
        c := model.GeoPoint{Lat: lat, Lng: lng}
        // Демо-зона: квадрат ±0.005° (~550×550 м) вокруг центра.
        park := []model.GeoPoint{
                {Lat: lat + 0.005, Lng: lng - 0.005},
                {Lat: lat + 0.005, Lng: lng + 0.005},
                {Lat: lat - 0.005, Lng: lng + 0.005},
                {Lat: lat - 0.005, Lng: lng - 0.005},
        }
        osm.PedZones = []spawn.OSMZone{{ID: "demo-park", Polygon: park, Lit: true}}
        // Исключение: полоса «трассы» к северу от зоны.
        osm.Exclusions = []spawn.OSMZone{{
                ID: "demo-road",
                Polygon: []model.GeoPoint{
                        {Lat: lat + 0.009, Lng: lng - 0.006},
                        {Lat: lat + 0.009, Lng: lng + 0.006},
                        {Lat: lat + 0.008, Lng: lng + 0.006},
                        {Lat: lat + 0.008, Lng: lng - 0.006},
                },
        }}
        // Пешая сеть: сетка точек внутри парка.
        for i := 0; i <= 10; i++ {
                for j := 0; j <= 10; j++ {
                        osm.FootPoints = append(osm.FootPoints, model.GeoPoint{
                                Lat: lat - 0.005 + 0.001*float64(i),
                                Lng: lng - 0.005 + 0.001*float64(j),
                        })
                }
        }
        _ = c
        return osm
}

func nodeNames(nodes []chainclient.NodeConfig) string {
        names := make([]string, len(nodes))
        for i, n := range nodes {
                names[i] = n.Name + "=" + n.URL
        }
        return strings.Join(names, ", ")
}

func expireLoop(ctx context.Context, st store.Store, every time.Duration) {
        t := time.NewTicker(every)
        defer t.Stop()
        for {
                select {
                case <-ctx.Done():
                        return
                case <-t.C:
                        if n, err := st.ExpireStaleSpawns(time.Now()); err == nil && n > 0 {
                                log.Printf("[shards] истекло осколков: %d", n)
                        }
                }
        }
}

// newUUIDFn — UUID v4 (совместно с api-слоем).
var newUUIDFn = api.NewUUID
