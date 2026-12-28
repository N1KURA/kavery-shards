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

	"shards/internal/anticheat"
	"shards/internal/api"
	"shards/internal/attestation"
	"shards/internal/auth"
	"shards/internal/batcher"
	"shards/internal/cache"
	"shards/internal/chainclient"
	"shards/internal/challenge"
	"shards/internal/kaverytx"
	"shards/internal/osmfetch"
	"shards/internal/payout"
	"shards/internal/playintegrity"
	"shards/internal/spawn"
	"shards/internal/store"
	"shards/internal/store/mem"
	"shards/internal/store/pg"
	"shards/internal/tee"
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

	// ── Auth Service (ТЗ 3.3; TEE-проверка — в api-слое) ──
	authSvc, err := auth.NewService(st, auth.BasicVerifier{}, cfg.jwtSecret)
	if err != nil {
		log.Fatalf("auth: %v", err)
	}

	// ── Одноразовые challenge для TEE-подписи (ТЗ п.2.1) ──
	var chStore challenge.Store
	if pgStore, ok := st.(*pg.Store); ok {
		chStore = challenge.NewPGStore(pgStore.Pool())
	} else {
		chStore = challenge.NewMemStore()
	}
	chSvc := challenge.NewService(chStore, api.NewUUID).WithTTL(cfg.challengeTTL)
	log.Printf("[shards] challenge TTL: %s (ATTEST_CHALLENGE_TTL)", cfg.challengeTTL)

	// ── Верификатор TEE-аттестации Android (ТЗ п.2) ──
	teeCfg := tee.Config{
		APKCertSHA256:       cfg.apkCertSHA256,
		PackageNames:        splitCommaList(cfg.apkPackage, tee.DefaultPackage),
		RequireVerifiedBoot: cfg.requireVerifiedBoot,
		TestRootPEM:         cfg.testRootPEM,
	}
	if cfg.apkCertSHA256 == "" {
		log.Printf("[shards] ВНИМАНИЕ: APK_CERT_SHA256 не задан — регистрация/сканы/аттестации ОТКЛОНЯЮТСЯ (fail-closed, ТЗ п.2.3)")
	} else {
		log.Printf("[shards] APK_CERT_SHA256: %s… (REQUIRE_VERIFIED_BOOT=%v)", cfg.apkCertSHA256[:min(8, len(cfg.apkCertSHA256))], cfg.requireVerifiedBoot)
	}
	// Пакеты аттестации — в лог: сверка shards.env с applicationId APK
	// без чтения env вручную (полевой баг CI #96: apk_package_mismatch).
	log.Printf("[shards] APK_PACKAGE: %s (allowlist пакетов TEE-аттестации; APK_PACKAGE через запятую)",
		strings.Join(teeCfg.PackageNames, ", "))
	if cfg.testRootPEM != nil {
		log.Printf("[shards] ВНИМАНИЕ: ATTEST_TEST_ROOT_PEM задан — тестовый корень активен. В ПРОДЕ ЭТОГО БЫТЬ НЕ ДОЛЖНО")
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

	// ── Выплаты KERY (отдельный ключ от батчей; graceful skip без env) ──
	paySvc := buildPayoutService(cfg, st)

	// ── OSM-источник (ТЗ 1.2, 3.1, 13) ──
	// В pg-режиме — ДИНАМИЧЕСКИЙ источник: Overpass API по bbox вокруг GPS
	// игрока с кэшем в PostGIS (osmfetch). Фиксированных координат нет ни в
	// конфигурации, ни в коде: спавн всегда вокруг активного игрока, и если
	// данных OSM для его точки нет — спавна нет (fail-closed, ТЗ 13).
	// В memory-режиме — базовая проверка безопасности (dev/тесты).
	var osm spawn.OSMSource
	if pgStore, ok := st.(*pg.Store); ok {
		src := pg.NewOSMSource(pgStore)
		fetch := osmfetch.New(cfg.overpassURLs, pgStore, cfg.overpassTTL)
		src.SetPreparer(fetch)
		osm = src
		log.Printf("[shards] OSM-фильтр: PostGIS + динамический Overpass (bbox вокруг игрока, кэш в PostGIS, %d эндпоинта)", len(cfg.overpassURLs))
	} else {
		osm = &spawn.BasicChecker{}
		log.Printf("[shards] OSM-фильтр: базовая проверка (STORE=memory) — динамический спавн вокруг GPS активных игроков; полный OSM — pg-режим")
	}

	// ── Сервисы ──
	spawner := spawn.NewService(st, cc, osm, st.Zones, api.NewUUID, cfg.rewardNit, cfg.partnerMult)
	attSvc := attestation.NewService(st, cc, chSvc, teeCfg, hub, api.NewUUID)

	// Play Integrity (ТЗ п.2.4): опционально, только если заданы GCP-ключи.
	if cfg.playIntegrityProjectID != "" && cfg.playIntegritySAJSON != "" {
		pi, err := playintegrity.New(cfg.playIntegrityProjectID, cfg.playIntegritySAJSON, teeCfg.PackageNames[0])
		if err != nil {
			log.Printf("[shards] ВНИМАНИЕ: Play Integrity не включён: %v", err)
		} else {
			attSvc.SetPlayIntegrity(pi)
			log.Printf("[shards] Play Integrity включён: проект %s (требуется MEETS_DEVICE_INTEGRITY)", cfg.playIntegrityProjectID)
		}
	}

	metrics := &api.Metrics{}
	flagger := anticheat.NewFlagger(nil)
	deps := &api.Deps{
		Auth:       authSvc,
		Spawner:    spawner,
		Att:        attSvc,
		Hub:        hub,
		Store:      st,
		Cache:      cc,
		Challenges: chSvc,
		Tee:        teeCfg,
		Flagger:    flagger,
		Batches:    func(limit int) (any, error) { return st.Batches(limit) },
		SeasonGoal: cfg.seasonGoal,
		Metrics:    metrics,
		Tracker:    api.NewIPTracker(),
	}

	// ── Batcher (ТЗ 3.7: раз в минуту) ──
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if chain != nil {
		b := batcher.New(st, chain, hub, cfg.batchInterval, cfg.batchMax)
		go b.Run(ctx)
	}

	// ── Выплаты KERY игрокам (PAYOUT_KEY_HEX/PAYOUT_ADDR, отдельный от батчей ключ) ──
	if paySvc != nil {
		// payout ТОЛЬКО за проверенные аттестации (verified=true, флаги
		// пусты, mock=false; ТЗ п.6.1); pending_address → queued при
		// PATCH /api/v1/me/wallet; serialized воркер: одна tx за раз.
		attSvc.SetRewardSink(paySvc)
		deps.OnWalletBound = paySvc.QueueForAddress
		go paySvc.Run(ctx)
	}
	// Теневой бан (ТЗ п.6.3): заморозка queued/pending_address выплат.
	attSvc.SetOnBan(func(userID string) {
		if paySvc != nil {
			if n, err := st.FreezeUserPayouts(userID, "shadowban: заморожено до ручного разбора (ТЗ п.6.3)"); err == nil && n > 0 {
				log.Printf("[payout] теневой бан user-хеш=%s: заморожено выплат %d", anticheat.UIDHash(userID), n)
			}
		}
	})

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
	seasonGoal    int
	overpassURLs  []string
	overpassTTL   time.Duration

	// Выплаты KERY игрокам (отдельный ключ; SERVER_KEY_HEX — только батчи).
	payoutKeyHex      string
	payoutAddr        string
	payoutMaxAttempts int
	payoutPoll        time.Duration

	// Античит (ТЗ п.2/п.12.2): TEE-аттестация, challenge, Play Integrity.
	apkCertSHA256          string
	apkPackage             string // ожидаемые пакеты через запятую (env APK_PACKAGE)
	requireVerifiedBoot    bool
	challengeTTL           time.Duration
	testRootPEM            []byte
	playIntegrityProjectID string
	playIntegritySAJSON    string
}

func loadConfig() config {
	c := config{
		port:              env("SHARDS_PORT", "8080"),
		storeMode:         strings.ToLower(env("STORE", "memory")),
		databaseURL:       env("DATABASE_URL", ""),
		migrate:           envBool("MIGRATE", true),
		cacheMode:         strings.ToLower(env("CACHE", "memory")),
		redisAddr:         env("REDIS_ADDR", "localhost:6379"),
		jwtSecret:         env("JWT_SECRET", ""),
		serverKeyHex:      env("SERVER_KEY_HEX", ""),
		rewardNit:         int64(atoiDefault(env("REWARD_NIT", "1000000"), 1000000)),
		partnerMult:       atofDefault(env("PARTNER_MULT", "3.0"), 3.0),
		seasonGoal:        atoiDefault(env("SEASON_GOAL", "1000"), 1000),
		batchInterval:     time.Minute,
		batchMax:          atoiDefault(env("BATCH_MAX", "200"), 200),
		overpassTTL:       DefaultDuration(env("OVERPASS_TTL", "168h"), osmfetch.DefaultTTL),
		payoutKeyHex:      env("PAYOUT_KEY_HEX", ""),
		payoutAddr:        env("PAYOUT_ADDR", ""),
		payoutMaxAttempts: atoiDefault(env("PAYOUT_MAX_ATTEMPTS", "5"), payout.DefaultMaxAttempts),
		payoutPoll:        DefaultDuration(env("PAYOUT_POLL", "15s"), payout.DefaultPoll),

		// Античит (ТЗ п.2/п.12.2).
		apkCertSHA256:          strings.ToUpper(strings.TrimSpace(env("APK_CERT_SHA256", ""))),
		apkPackage:             env("APK_PACKAGE", tee.DefaultPackage),
		requireVerifiedBoot:    envBool("REQUIRE_VERIFIED_BOOT", true),
		challengeTTL:           DefaultDuration(env("ATTEST_CHALLENGE_TTL", "60s"), challenge.DefaultTTL),
		testRootPEM:            loadTestRoot(env("ATTEST_TEST_ROOT_PEM", "")),
		playIntegrityProjectID: env("PLAY_INTEGRITY_PROJECT_ID", ""),
		playIntegritySAJSON:    env("PLAY_INTEGRITY_SA_JSON", ""),
	}
	for _, part := range strings.Split(env("OVERPASS_URL", strings.Join(osmfetch.DefaultEndpoints, ",")), ",") {
		if part = strings.TrimSpace(part); part != "" {
			c.overpassURLs = append(c.overpassURLs, part)
		}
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

// loadTestRoot — ATTEST_TEST_ROOT_PEM: только тесты (ТЗ п.2.2). Значение —
// inline PEM (-----BEGIN CERTIFICATE-----) или путь к файлу.
func loadTestRoot(v string) []byte {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if strings.Contains(v, "BEGIN CERTIFICATE") {
		return []byte(v)
	}
	b, err := os.ReadFile(v)
	if err != nil {
		log.Printf("[shards] ВНИМАНИЕ: ATTEST_TEST_ROOT_PEM не прочитан: %v", err)
		return nil
	}
	return b
}

// envBool — булево окружение: 1/true/yes/on (регистронезависимо).
func envBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// DefaultDuration — разбор длительности с фоллбеком.
func DefaultDuration(s string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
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

// splitCommaList — «a, b,,c» → [a b c]; пустой результат → fallback.
// APK_PACKAGE допускает несколько ожидаемых пакетов через запятую
// (allowlist аттестации — совпадение с любым).
func splitCommaList(s, fallback string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		out = []string{fallback}
	}
	return out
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

func nodeNames(nodes []chainclient.NodeConfig) string {
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		names = append(names, n.Name+"="+n.URL)
	}
	return strings.Join(names, ", ")
}

// buildPayoutService — выплаты KERY игрокам (без правок ядра):
//   - PAYOUT_KEY_HEX не задан (или узлов нет) → nil, выплаты выключены
//     (graceful skip); батчи работают как раньше, SERVER_KEY_HEX не трогается;
//   - PAYOUT_ADDR задан и не совпадает с адресом ключа → выплаты отключены
//     с предупреждением (адрес отправителя определяет ключ).
func buildPayoutService(cfg config, st store.Store) *payout.Service {
	if cfg.payoutKeyHex == "" {
		log.Printf("[shards] PAYOUT_KEY_HEX не задан — выплаты KERY отключены (батчи работают как раньше)")
		return nil
	}
	if len(cfg.kaveryNodes) == 0 {
		log.Printf("[shards] PAYOUT_KEY_HEX задан, но KAVERY_NODES пуст — выплаты KERY отключены")
		return nil
	}
	pk, err := loadPayoutKey(cfg.payoutKeyHex)
	if err != nil {
		log.Printf("[shards] ВНИМАНИЕ: %v — выплаты KERY отключены", err)
		return nil
	}
	from := pk.Address()
	if cfg.payoutAddr != "" && !strings.EqualFold(strings.TrimSpace(cfg.payoutAddr), from) {
		log.Printf("[shards] ВНИМАНИЕ: PAYOUT_ADDR=%s не совпадает с адресом ключа PAYOUT_KEY_HEX=%s — выплаты KERY отключены",
			strings.TrimSpace(cfg.payoutAddr), from)
		return nil
	}
	pchain, err := chainclient.NewClient(cfg.kaveryNodes, pk)
	if err != nil {
		log.Printf("[shards] ВНИМАНИЕ: chain client выплат: %v — выплаты KERY отключены", err)
		return nil
	}
	svc := payout.New(st, pchain, pk, from).
		WithMaxAttempts(cfg.payoutMaxAttempts).
		WithPoll(cfg.payoutPoll)
	log.Printf("[shards] выплаты KERY включены: from=%s (узлы: %s)", from, nodeNames(cfg.kaveryNodes))
	return svc
}

// loadPayoutKey — PAYOUT_KEY_HEX: 32 байта hex (cmd/kavery-keygen).
func loadPayoutKey(hexKey string) (*kaverytx.Key, error) {
	seed, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil || len(seed) != 32 {
		return nil, fmt.Errorf("PAYOUT_KEY_HEX: ожидается 32 байта hex, получено %d байт", len(seed))
	}
	return kaverytx.NewKeyFromSeed(seed)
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
