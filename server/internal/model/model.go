// Package model — доменные типы MVP-1 «Kavery Shards» (ТЗ v1.1, раздел 5).
package model

import "time"

// GeoPoint — точка WGS84 (EPSG:4326). Lat/Lng — градусы (float64).
type GeoPoint struct {
        Lat float64 `json:"lat"`
        Lng float64 `json:"lng"`
}

// SensorSample — одна точка сенсорной трассы (ТЗ 3.2, п.5):
// непрерывность dist ≤ 2 м/с × dt, согласованность акселерометра/гироскопа/магнитометра.
type SensorSample struct {
        T       float64 `json:"t"` // секунды от начала трассы
        Lat     float64 `json:"lat"`
        Lng     float64 `json:"lng"`
        AccM    float64 `json:"acc_m"`   // модуль ускорения, м/с² (включая g)
        GyroM   float64 `json:"gyro_m"`  // модуль угловой скорости, рад/с
        MagM    float64 `json:"mag_m"`   // модуль магнитного поля, мкТл
        Heading float64 `json:"heading"` // курс, градусы (0–359)
}

// DeviceID — UUID v4 в secure storage (ТЗ 3.3: никаких PII).
type UserSettings struct {
        RadarRadiusM int `json:"radar_radius_m"` // 200–500 м (ТЗ 3.4)
}

type User struct {
        ID            string       `json:"id"`
        DeviceID      string       `json:"device_id"`
        Balance       int64        `json:"balance"`    // в «нитах» монеты Shards (1 монета = 1 000 000)
        Reputation    int          `json:"reputation"` // 0..100
        Flags         []string     `json:"flags"`      // анти-фрод флаги (ТЗ 3.5)
        ShadowBan     bool         `json:"shadow_ban"` // ≥3 флагов → аттестации не фиксируются
        KaveryAddress string       `json:"kavery_address,omitempty"` // «0x» + 40 hex — адрес кошелька Kavery для будущих выплат (приватный ключ в приложение НЕ вводится)
        CreatedAt     time.Time    `json:"created_at"`
        Settings      UserSettings `json:"settings"`
}

// Статусы осколка (ТЗ 3.2: active → claimed; истёкший → expired).
const (
        SpawnStatusActive  = "active"
        SpawnStatusClaimed = "claimed"
        SpawnStatusExpired = "expired"
)

type Spawn struct {
        ID             string    `json:"id"`
        Point          GeoPoint  `json:"point"`
        ZoneID         string    `json:"zone_id"`               // osm_zone_id пешеходной зоны
        SeedServerHash string    `json:"seed_server_hash"`      // SHA256(seed_server) — публичный лог
        SeedServer     string    `json:"seed_server,omitempty"` // раскрывается после подписания (ТЗ 3.1 п.7)
        SeedFinal      string    `json:"-"`                     // SHA256(seed_server + seed_player)
        ExpiresAt      time.Time `json:"expires_at"`
        Nullifier      string    `json:"-"`
        Status         string    `json:"status"`
        CreatedBy      string    `json:"created_by"` // для кого спавн создан (лимит ≤3 активных, ТЗ 3.1)
        ClaimedBy      string    `json:"claimed_by,omitempty"`
        Reward         int64     `json:"reward"`   // фиксированная награда, нит (ТЗ 1.2: без лудомании)
        Partner        bool      `json:"partner"`  // закрытая партнёрская зона (×reward_multiplier)
        District       string    `json:"district"` // geohash-5 ячейка для лимита «≤20 спавнов/час на район»
        CreatedAt      time.Time `json:"created_at"`
}

// Статусы аттестации (ТЗ 3.2: pending → batched; rejected).
const (
        AttStatusPending  = "pending"
        AttStatusBatched  = "batched"
        AttStatusRejected = "rejected"
)

type Attestation struct {
        ID                string         `json:"id"`
        SpawnID           string         `json:"spawn_id"`
        UserID            string         `json:"user_id"`
        Point             GeoPoint       `json:"point"`
        Timestamp         time.Time      `json:"timestamp"`
        DeviceAttestation string         `json:"device_attestation"`
        SensorTrace       []SensorSample `json:"sensor_trace"`
        Nullifier         string         `json:"nullifier"`
        Status            string         `json:"status"`
        BatchID           int64          `json:"batch_id"`
        RejectReason      string         `json:"reject_reason,omitempty"`
        IP                string         `json:"-"`
        CreatedAt         time.Time      `json:"created_at"`
}

type Batch struct {
        ID                int64      `json:"id"`
        MerkleRoot        string     `json:"merkle_root"`
        TxHash            string     `json:"tx_hash"`
        TxID              string     `json:"tx_id"`
        IncludedAt        *time.Time `json:"included_at,omitempty"`
        BlockHeight       int64      `json:"block_height,omitempty"`
        AttestationsCount int        `json:"attestations_count"`
        SeqFrom           int64      `json:"seq_from"`
        SeqTo             int64      `json:"seq_to"`
}

// Статусы выплаты (выплаты KERY игрокам, ТЗ «выплаты»):
// pending_address — награда зафиксирована, адреса кошелька у игрока ещё нет;
// queued — стоит в очереди воркера; sent — включена в блок; failed —
// исчерпаны попытки (PAYOUT_MAX_ATTEMPTS), требует ручного разбора.
const (
        PayoutStatusPendingAddress = "pending_address"
        PayoutStatusQueued         = "queued"
        PayoutStatusSent           = "sent"
        PayoutStatusFailed         = "failed"
)

// Payout — выплата KERY игроку: обычный Transfer с выплатного адреса
// (PAYOUT_ADDR → users.kavery_address, fee=0), зеркалит награду,
// начисленную в PostgreSQL за принятую аттестацию.
type Payout struct {
        ID          int64      `json:"id"`
        UserID      string     `json:"user_id"`
        Address     string     `json:"address"`                  // получатель («0x» + 40 hex); пусто для pending_address
        AmountNit   int64      `json:"amount_nit"`               // сумма в нитах (1 KERY = 1 000 000 нит)
        Status      string     `json:"status"`
        TxHash      string     `json:"tx_hash,omitempty"`        // id транзакции Kavery (пишется сразу после приёма в узел)
        BlockHeight int64      `json:"block_height,omitempty"`
        Attempts    int        `json:"attempts"`
        Error       string     `json:"error,omitempty"`          // последняя ошибка отправки
        CreatedAt   time.Time  `json:"created_at"`
        SentAt      *time.Time `json:"sent_at,omitempty"`
}

// Zone — закрытая партнёрская зона (ТЗ 5: polygon, reward_multiplier, active_from/to).
type Zone struct {
        ID               string     `json:"id"`
        Name             string     `json:"name"`
        Polygon          []GeoPoint `json:"polygon"` // простой полигон (MVP-1; PostGIS — в pg-слое)
        RewardMultiplier float64    `json:"reward_multiplier"`
        ActiveFrom       time.Time  `json:"active_from"`
        ActiveTo         time.Time  `json:"active_to"`
}
