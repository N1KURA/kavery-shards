// Package model — доменные типы MVP-1 «Kavery Shards» (ТЗ v1.1, раздел 5).
package model

import "time"

// GeoPoint — точка WGS84 (EPSG:4326). Lat/Lng — градусы (float64).
type GeoPoint struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// SensorSample — одна точка трассы движения (ТЗ «закрыть читерство» п.5):
// 12–20 точек с шагом 250 мс, t_ms — монотонное время от старта сбора;
// accuracy_m — точность GPS точки (м), acc/gyro/mag — модули, heading_deg — курс.
type SensorSample struct {
	TMS        int64   `json:"t_ms"` // мс от начала трассы (0, 250, 500…)
	Lat        float64 `json:"lat"`
	Lng        float64 `json:"lng"`
	AccuracyM  float64 `json:"accuracy_m"`  // точность GPS, м (≤30)
	AccM       float64 `json:"acc_m"`       // модуль ускорения, м/с² (включая g)
	GyroM      float64 `json:"gyro_m"`      // модуль угловой скорости, рад/с
	MagM       float64 `json:"mag_m"`       // модуль магнитного поля, мкТл
	HeadingDeg float64 `json:"heading_deg"` // курс, градусы [0, 360)
}

// TracePoint — алиас точки трассы (клиентское имя; формат тот же).
type TracePoint = SensorSample

// DeviceProof — TEE-аттестация устройства (Android Key Attestation):
// цепочка X.509 до корня Google + подпись challenge приватным ключом
// из AndroidKeyStore. Сервер не доверяет ни одному строковому «токену»:
// только проверяемая цепочка и подпись (ТЗ п.2).
type DeviceProof struct {
	ChallengeID     string   `json:"challenge_id"`
	CertChain       []string `json:"cert_chain"`       // base64 DER, лист → корень
	SignatureBase64 string   `json:"signature_base64"` // подпись challenge
	PayloadHashHex  string   `json:"payload_hash_hex,omitempty"`
	MockDetected    bool     `json:"mock_detected,omitempty"`
}

// DeviceID — UUID v4 в secure storage (ТЗ 3.3: никаких PII).
type UserSettings struct {
	RadarRadiusM int `json:"radar_radius_m"` // 200–500 м (ТЗ 3.4)
}

type User struct {
	ID            string       `json:"id"`
	DeviceID      string       `json:"device_id"`
	Balance       int64        `json:"balance"`                  // в «нитах» монеты Shards (1 монета = 1 000 000)
	Reputation    int          `json:"reputation"`               // 0..100
	Flags         []string     `json:"flags"`                    // анти-фрод флаги (ТЗ 3.5)
	ShadowBan     bool         `json:"shadow_ban"`               // ≥3 флагов → аттестации не фиксируются
	DeviceKeyFP   string       `json:"device_key_fp,omitempty"`  // SHA256(pubkey) зарегистрированного TEE-ключа
	AttemptFlags  int          `json:"attempt_flags"`            // счётчик флагов попыток (≥3 → теневой бан, ТЗ п.7)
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
	UserID         string    `json:"user_id,omitempty"` // персональный спавн: только этот игрок видит/подписывает (ТЗ п.4)
	CreatedBy      string    `json:"created_by"`        // для кого спавн создан (= UserID для новых)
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
	ChallengeID       string         `json:"challenge_id,omitempty"`  // attestation-challenge (одноразовый, user+spawn)
	TraceHash         string         `json:"trace_hash,omitempty"`    // SHA256(canonical_json(sensor_trace))
	DeviceKeyFP       string         `json:"device_key_fp,omitempty"` // SHA256(pubkey) TEE-ключа
	Verified          bool           `json:"verified"`                // все проверки пройдены
	MockDetected      bool           `json:"mock_detected"`           // признак mock-локации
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
	ID            int64      `json:"id"`
	UserID        string     `json:"user_id"`
	Address       string     `json:"address"`    // получатель («0x» + 40 hex); пусто для pending_address
	AmountNit     int64      `json:"amount_nit"` // сумма в нитах (1 KERY = 1 000 000 нит)
	Status        string     `json:"status"`
	AttestationID string     `json:"attestation_id,omitempty"` // аттестация-основание (verified=true; трассируемость, ТЗ п.6.4)
	TxHash        string     `json:"tx_hash,omitempty"`        // id транзакции Kavery (пишется сразу после приёма в узел)
	BlockHeight   int64      `json:"block_height,omitempty"`
	Attempts      int        `json:"attempts"`
	Error         string     `json:"error,omitempty"` // последняя ошибка отправки
	CreatedAt     time.Time  `json:"created_at"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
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
