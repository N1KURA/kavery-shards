package attestation

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"shards/internal/anticheat"
	"shards/internal/cache"
	"shards/internal/challenge"
	"shards/internal/model"
	"shards/internal/spawn"
	"shards/internal/store/mem"
	"shards/internal/testtee"
)

// capturePublisher — фиксирует события для проверки ТЗ 3.6.
type capturePublisher struct{ events []string }

func (c *capturePublisher) PublishBalanceUpdate(userID string, balance int64) {
	c.events = append(c.events, "balance:update")
}
func (c *capturePublisher) PublishSpawnClaimed(spawnID string) {
	c.events = append(c.events, "spawn:claimed")
}

// testOSM — тестовый парк: квадрат ±0.005° вокруг центра.
type testOSM struct{ center model.GeoPoint }

func (o *testOSM) PedestrianAt(p model.GeoPoint) (string, bool, bool) {
	lat, lng := o.center.Lat, o.center.Lng
	in := p.Lat <= lat+0.005 && p.Lat >= lat-0.005 && p.Lng <= lng+0.005 && p.Lng >= lng-0.005
	if in {
		return "test-park", true, true
	}
	return "", false, false
}
func (o *testOSM) ExcludedAt(model.GeoPoint) (bool, error) { return false, nil }
func (o *testOSM) FootwayNear(p model.GeoPoint, _ float64) (model.GeoPoint, bool) {
	return p, true
}

var seq = 0

func testUUID() string {
	seq++
	return "00000000-0000-4000-8000-0000000000" + string(rune('a'+seq%26))
}

// envAttest — полный контур античита на mem-хранилище: спавнер, challenge,
// TEE-верификатор на тестовом корне, аттестации.
type envAttest struct {
	st      *mem.Store
	cc      *cache.Mem
	spawner *spawn.Service
	ch      *challenge.Service
	svc     *Service
	ca      *testtee.CA
	pub     *capturePublisher
	center  model.GeoPoint
}

func newEnv(t *testing.T) *envAttest {
	t.Helper()
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	st := mem.New()
	cc := cache.NewMem()
	osm := &testOSM{center: center}
	spawner := spawn.NewService(st, cc, osm, st.Zones, testUUID, 1_000_000, 3.0)
	ca := testtee.NewCA()
	chSvc := challenge.NewService(challenge.NewMemStore(), testUUID)
	pub := &capturePublisher{}
	svc := NewService(st, cc, chSvc, ca.Config(true), pub, testUUID)
	return &envAttest{st: st, cc: cc, spawner: spawner, ch: chSvc, svc: svc, ca: ca, pub: pub, center: center}
}

// ensureUser — игрок в хранилище.
func (e *envAttest) ensureUser(t *testing.T, id string) *model.User {
	t.Helper()
	u := &model.User{ID: id, DeviceID: "dev-" + id, Reputation: 100, Flags: []string{}, Settings: model.UserSettings{RadarRadiusM: 300}}
	if err := e.st.CreateUser(u); err != nil {
		t.Fatalf("создание игрока %s: %v", id, err)
	}
	return u
}

// createSpawn — персональный спавн игрока (cooldown разносится по времени).
func (e *envAttest) createSpawn(t *testing.T, userID string, i int) *model.Spawn {
	t.Helper()
	now := time.Now().Add(time.Duration(i) * 121 * time.Second)
	sp, err := e.spawner.Create(userID, e.center, now)
	if err != nil {
		t.Fatalf("спавн %d: %v", i, err)
	}
	return sp
}

// retire — снять активный осколок (expired), чтобы создать следующий
// (лимит 1 активный спавн на игрока, ТЗ п.4.3).
func (e *envAttest) retire(sp *model.Spawn) {
	sp.Status = model.SpawnStatusExpired
	_ = e.st.UpdateSpawn(sp)
}

// validRequest — корректная подача: challenge + свежая TEE-цепочка (с этим
// challenge, как на реальном устройстве) + полная трасса движения к осколку
// + trace_hash.
func (e *envAttest) validRequest(t *testing.T, userID string, sp *model.Spawn) Request {
	t.Helper()
	return e.requestWithTrace(t, userID, sp, testtee.Walk(sp.Point, 32, 1.5))
}

// requestWithTrace — подача с заданной трассой: подпись TEE считается
// ровно над hash этой трассы (spawn_id|trace_hash).
func (e *envAttest) requestWithTrace(t *testing.T, userID string, sp *model.Spawn, trace []model.SensorSample) Request {
	t.Helper()
	_, ch, err := e.ch.IssueOut(challenge.KindAttestation, userID, sp.ID, "")
	if err != nil {
		t.Fatalf("challenge: %v", err)
	}
	chBytes, _ := hex.DecodeString(ch.ChallengeHex)
	chain := e.ca.Issue(testtee.Options{Challenge: chBytes})
	traceHash := testtee.WalkTraceHash(trace)
	proof := chain.Proof(ch.ChallengeID, ch.ChallengeHex, sp.ID+"|"+traceHash)
	last := trace[len(trace)-1]
	return Request{
		SpawnID:     sp.ID,
		Timestamp:   sp.CreatedAt.Add(3 * time.Second).UnixMilli(),
		Point:       model.GeoPoint{Lat: last.Lat, Lng: last.Lng},
		ChallengeID: ch.ChallengeID,
		DeviceAtt:   &proof,
		SensorTrace: trace,
		TraceHash:   traceHash,
	}
}

func rewardOf(sp *model.Spawn) int64 { return sp.Reward }

// ── 1. Happy path: полная валидная подача (ТЗ п.11.5) ──

func TestSubmitHappyPath(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	res, err := e.svc.Submit("player-1", e.validRequest(t, "player-1", sp), "ip")
	if err != nil {
		t.Fatalf("аттестация должна пройти: %v", err)
	}
	if !res.Accepted || res.Balance != rewardOf(sp) {
		t.Fatalf("accepted=%v balance=%d reward=%d", res.Accepted, res.Balance, res.Reward)
	}
	if !res.Attestation.Verified {
		t.Fatal("verified обязано быть true")
	}
	if res.Attestation.TraceHash == "" || res.Attestation.ChallengeID == "" || res.Attestation.DeviceKeyFP == "" {
		t.Fatal("trace_hash/challenge_id/device_key_fp обязаны сохраняться")
	}
	// Спавн claimed.
	sp2, _ := e.st.SpawnByID(sp.ID)
	if sp2.Status != model.SpawnStatusClaimed || sp2.ClaimedBy != "player-1" {
		t.Fatalf("спавн не claimed: %+v", sp2)
	}
	// WS события (ТЗ 3.6).
	if len(e.pub.events) != 2 {
		t.Fatalf("события: %v", e.pub.events)
	}
	// Payout без хука — нет.
	if ps := e.st.PayoutsByUser("player-1"); len(ps) != 0 {
		t.Fatalf("без RewardSink выплат быть не должно: %+v", ps)
	}
}

// ── 2. trace_incomplete=true → 422, баланс не изменился, payout не создан,
// флаг (ТЗ п.11.1) ──

func TestTraceIncompleteRejected(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	req := e.validRequest(t, "player-1", sp)
	yes := true
	req.TraceIncomplete = &yes
	res, err := e.svc.Submit("player-1", req, "ip")
	if err == nil {
		t.Fatal("trace_incomplete должен отклоняться")
	}
	if CodeOf(err) != "trace_incomplete_not_allowed" || HTTPStatus(err) != 422 {
		t.Fatalf("код: %s (%d)", CodeOf(err), HTTPStatus(err))
	}
	if res != nil {
		t.Fatal("результ быть не должно")
	}
	u, _ := e.st.UserByID("player-1")
	if u.Balance != 0 {
		t.Fatalf("баланс изменился: %d", u.Balance)
	}
	if u.AttemptFlags != 1 || u.Flags[0] != "trace_incomplete_not_allowed" {
		t.Fatalf("флаг: %d %v", u.AttemptFlags, u.Flags)
	}
	if ps := e.st.PayoutsByUser("player-1"); len(ps) != 0 {
		t.Fatalf("payout создан: %+v", ps)
	}
}

// ── 3. 5 точек → 422 trace_too_short + флаг (ТЗ п.11.2) ──

func TestTraceTooShort(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	req := e.requestWithTrace(t, "player-1", sp, func() []model.SensorSample {
		tr := testtee.Walk(sp.Point, 32, 1.5)
		return tr[:5]
	}())
	_, err := e.svc.Submit("player-1", req, "ip")
	if CodeOf(err) != "trace_too_short" || HTTPStatus(err) != 422 {
		t.Fatalf("5 точек → trace_too_short, получили %v", err)
	}
	u, _ := e.st.UserByID("player-1")
	if u.Balance != 0 || u.AttemptFlags != 1 {
		t.Fatalf("баланс/флаги: %d/%d", u.Balance, u.AttemptFlags)
	}
}

// ── 4. Одинаковые координаты → no_movement; константный accel →
// sensors_static (ТЗ п.11.3; impossible_speed за повтор фикса больше
// не ставится — шум-толерантная геометрия) ──

func TestNoMovementAndStaticSensors(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	req := e.requestWithTrace(t, "player-1", sp, func() []model.SensorSample {
		tr := testtee.Walk(sp.Point, 32, 1.5)
		for i := range tr {
			tr[i].Lat = tr[0].Lat
			tr[i].Lng = tr[0].Lng
		}
		return tr
	}())
	_, err := e.svc.Submit("player-1", req, "ip")
	if CodeOf(err) != "impossible_speed" && CodeOf(err) != "no_movement" {
		t.Fatalf("стояние: %v", err)
	}
	// Стояние не должно ставить флаг (шум GPS/медленное движение — не malicious;
	// impossible_speed и no_movement в этом сценарии без бана).
	u, _ := e.st.UserByID("player-1")
	if u.AttemptFlags != 0 {
		t.Fatalf("стояние не должно флагаться, флаги: %d %v", u.AttemptFlags, u.Flags)
	}

	e.retire(sp)
	sp2 := e.createSpawn(t, "player-1", 1)
	req2 := e.requestWithTrace(t, "player-1", sp2, func() []model.SensorSample {
		tr := testtee.Walk(sp2.Point, 32, 1.5)
		for i := range tr {
			tr[i].AccM = 9.8
			tr[i].GyroM = 0
			tr[i].MagM = 48
		}
		return tr
	}())
	_, err = e.svc.Submit("player-1", req2, "ip")
	if CodeOf(err) != "sensors_static" {
		t.Fatalf("константные датчики → sensors_static, получили %v", err)
	}
}

// ── 5. Прыжок 100 м за шаг → impossible_speed/teleport (ТЗ п.11.4);
// отказ БЕЗ флага — impossible_speed не malicious (полевой баг eb68f59) ──

func TestImpossibleSpeed(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	req := e.requestWithTrace(t, "player-1", sp, func() []model.SensorSample {
		tr := testtee.Walk(sp.Point, 32, 1.5)
		tr[7].Lat += 100.0 / 111320.0
		return tr
	}())
	_, err := e.svc.Submit("player-1", req, "ip")
	if CodeOf(err) != "impossible_speed" && CodeOf(err) != "trace_displacement" {
		t.Fatalf("прыжок: %v", err)
	}
	u, _ := e.st.UserByID("player-1")
	if u.AttemptFlags != 0 {
		t.Fatalf("impossible_speed не должен флагаться, флаги: %d %v", u.AttemptFlags, u.Flags)
	}
}

// ── 6. Валидная TEE → payout queued с attestation_id (ТЗ п.11.5, п.6) ──

func TestSubmitCreatesPayoutWithAttestationID(t *testing.T) {
	e := newEnv(t)
	paySvc, playerAddr := newPayoutEnv(t, e.st)
	e.svc.SetRewardSink(paySvc)
	ensureUserAddr(t, e, "p-addr", playerAddr)
	sp := e.createSpawn(t, "p-addr", 0)

	res, err := e.svc.Submit("p-addr", e.validRequest(t, "p-addr", sp), "ip")
	if err != nil {
		t.Fatalf("аттестация: %v", err)
	}
	ps := e.st.PayoutsByUser("p-addr")
	if len(ps) != 1 {
		t.Fatalf("выплат: %d", len(ps))
	}
	if ps[0].Status != model.PayoutStatusQueued || ps[0].Address != playerAddr ||
		ps[0].AmountNit != res.Reward || ps[0].AttestationID != res.Attestation.ID {
		t.Fatalf("payout: %+v (attestation %s)", ps[0], res.Attestation.ID)
	}
}

func TestSubmitWithoutRewardSinkNoPayouts(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "p-plain")
	sp := e.createSpawn(t, "p-plain", 0)
	if _, err := e.svc.Submit("p-plain", e.validRequest(t, "p-plain", sp), "ip"); err != nil {
		t.Fatalf("аттестация: %v", err)
	}
	if ps := e.st.PayoutsByUser("p-plain"); len(ps) != 0 {
		t.Fatalf("без хука созданы выплаты: %+v", ps)
	}
}

// ── 7. Без TEE / чужая подпись / просроченный challenge → 403, no payout
// (ТЗ п.11.6) ──

func TestMissingOrBadTEE(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	// Без device_attestation.
	req := e.validRequest(t, "player-1", sp)
	req.DeviceAtt = nil
	_, err := e.svc.Submit("player-1", req, "ip")
	if CodeOf(err) != "device_attestation_required" || HTTPStatus(err) != 403 {
		t.Fatalf("без TEE: %v", err)
	}

	// Подпись над другим payload (клиент подписал не то, что отправил).
	e.retire(sp)
	sp2 := e.createSpawn(t, "player-1", 1)
	_, ch2, _ := e.ch.IssueOut(challenge.KindAttestation, "player-1", sp2.ID, "")
	chBytes2, _ := hex.DecodeString(ch2.ChallengeHex)
	chain2 := e.ca.Issue(testtee.Options{Challenge: chBytes2})
	trace2 := testtee.Walk(sp2.Point, 32, 1.5)
	hash2 := testtee.WalkTraceHash(trace2)
	proof2 := chain2.Proof(ch2.ChallengeID, ch2.ChallengeHex, "wrong-payload") // подпись не над spawn_id|trace_hash
	last2 := trace2[len(trace2)-1]
	req2 := Request{
		SpawnID: sp2.ID, Point: model.GeoPoint{Lat: last2.Lat, Lng: last2.Lng},
		ChallengeID: ch2.ChallengeID, DeviceAtt: &proof2,
		SensorTrace: trace2, TraceHash: hash2,
	}
	_, err = e.svc.Submit("player-1", req2, "ip")
	if CodeOf(err) != "bad_device_attestation" {
		t.Fatalf("чужая подпись: %v", err)
	}

	// Просроченный challenge: выпуск при реальных часах, потребление
	// через 2 минуты (заморозка часов после выпуска).
	e.retire(sp2)
	sp3 := e.createSpawn(t, "player-1", 2)
	_, ch, _ := e.ch.IssueOut(challenge.KindAttestation, "player-1", sp3.ID, "")
	base := time.Now()
	frozen := func() time.Time { return base.Add(2 * time.Minute) }
	e.ch = e.ch.WithNow(frozen)
	e.svc = e.svc.WithNow(frozen)
	chBytes3, _ := hex.DecodeString(ch.ChallengeHex)
	chain3 := e.ca.Issue(testtee.Options{Challenge: chBytes3})
	trace := testtee.Walk(sp3.Point, 32, 1.5)
	traceHash := testtee.WalkTraceHash(trace)
	proof := chain3.Proof(ch.ChallengeID, ch.ChallengeHex, sp3.ID+"|"+traceHash)
	last := trace[len(trace)-1]
	req3 := Request{
		SpawnID: sp3.ID, Point: model.GeoPoint{Lat: last.Lat, Lng: last.Lng},
		ChallengeID: ch.ChallengeID, DeviceAtt: &proof,
		SensorTrace: trace, TraceHash: traceHash,
	}
	_, err = e.svc.Submit("player-1", req3, "ip")
	if err == nil || !strings.Contains(err.Error(), "challenge") {
		t.Fatalf("просроченный challenge: %v", err)
	}

	// Выплат нет.
	if ps := e.st.PayoutsByUser("player-1"); len(ps) != 0 {
		t.Fatalf("payout создан: %+v", ps)
	}
}

// ── 8. Чужой spawn_id → 403 foreign_spawn + флаг (ТЗ п.11.7) ──

func TestForeignSpawn(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	e.ensureUser(t, "player-2")
	sp := e.createSpawn(t, "player-2", 0) // чужой осколок

	req := e.validRequest(t, "player-1", sp)
	_, err := e.svc.Submit("player-1", req, "ip")
	if CodeOf(err) != "foreign_spawn" || HTTPStatus(err) != 403 {
		t.Fatalf("чужой спавн: %v", err)
	}
	u, _ := e.st.UserByID("player-1")
	if u.AttemptFlags != 1 {
		t.Fatalf("флаг не поставлен: %d", u.AttemptFlags)
	}
	if u.Balance != 0 {
		t.Fatalf("баланс: %d", u.Balance)
	}
}

// ── 9. Replay того же challenge → 409 + флаг (ТЗ п.11.8) ──

func TestReplayRejected(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	req := e.validRequest(t, "player-1", sp)
	if _, err := e.svc.Submit("player-1", req, "ip"); err != nil {
		t.Fatalf("первая подача: %v", err)
	}
	// Повтор той же подачи (challenge одноразовый).
	_, err := e.svc.Submit("player-1", req, "ip")
	if CodeOf(err) != "replay" {
		t.Fatalf("replay: %v", err)
	}
	u, _ := e.st.UserByID("player-1")
	if u.Balance != rewardOf(sp) {
		t.Fatalf("баланс после replay изменился: %d", u.Balance)
	}
	if u.AttemptFlags != 1 {
		t.Fatalf("флаг replay: %d", u.AttemptFlags)
	}
}

// ── 10. mock_detected=true → 422, payout не создан (ТЗ п.11.9) ──

func TestMockLocationRejected(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	req := e.validRequest(t, "player-1", sp)
	req.MockDetected = true
	_, err := e.svc.Submit("player-1", req, "ip")
	if CodeOf(err) != "mock_location" || HTTPStatus(err) != 422 {
		t.Fatalf("mock: %v", err)
	}
	u, _ := e.st.UserByID("player-1")
	if u.Balance != 0 || u.AttemptFlags != 1 {
		t.Fatalf("баланс/флаги: %d/%d", u.Balance, u.AttemptFlags)
	}
}

// ── 11. point_mismatch: point не совпадает с последней точкой трассы ──

func TestPointMismatch(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	req := e.validRequest(t, "player-1", sp)
	req.Point = sp.Point // точка осколка, а не последняя точка трассы (24.9 м)
	_, err := e.svc.Submit("player-1", req, "ip")
	if CodeOf(err) != "point_mismatch" {
		t.Fatalf("point mismatch: %v", err)
	}
}

// ── 12. 3 флага → теневой бан; после — 403 shadowbanned (ТЗ п.11.12) ──

func TestShadowBanAfterThreeFlags(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	// Три malicious-попытки: trace_incomplete, mock, trace_incomplete.
	req := e.validRequest(t, "player-1", sp)
	yes := true
	req.TraceIncomplete = &yes
	_, _ = e.svc.Submit("player-1", req, "ip")

	req2 := e.validRequest(t, "player-1", sp)
	req2.MockDetected = true
	_, _ = e.svc.Submit("player-1", req2, "ip")

	// Третий флаг — повтор trace_incomplete (challenge не потребляется при отказе).
	req3 := e.validRequest(t, "player-1", sp)
	req3.TraceIncomplete = &yes
	_, _ = e.svc.Submit("player-1", req3, "ip")

	u, _ := e.st.UserByID("player-1")
	if !u.ShadowBan {
		t.Fatalf("после 3 флагов должен быть теневой бан: %d %v", u.AttemptFlags, u.Flags)
	}

	// Валидная подача от забаненного → 403 shadowbanned.
	e.retire(sp)
	sp2 := e.createSpawn(t, "player-1", 1)
	_, err := e.svc.Submit("player-1", e.validRequest(t, "player-1", sp2), "ip")
	if CodeOf(err) != "shadowbanned" || HTTPStatus(err) != 403 {
		t.Fatalf("shadowban: %v", err)
	}
}

// ── 13. Привязка TEE-ключа: свежая TEE-аттестация обновляет отпечаток
// (ТЗ п.2.1/п.2.2) ──

func TestDeviceKeyBinding(t *testing.T) {
	e := newEnv(t)
	e.ensureUser(t, "player-1")
	sp := e.createSpawn(t, "player-1", 0)

	// Первая подача привязывает ключ.
	res, err := e.svc.Submit("player-1", e.validRequest(t, "player-1", sp), "ip")
	if err != nil {
		t.Fatalf("первая: %v", err)
	}
	u, _ := e.st.UserByID("player-1")
	if u.DeviceKeyFP == "" || u.DeviceKeyFP != res.Attestation.DeviceKeyFP {
		t.Fatalf("device_key_fp не привязан: %q", u.DeviceKeyFP)
	}
	fp1 := u.DeviceKeyFP

	// Вторая подача ДРУГОЙ TEE-ключом (новый ключ под новый challenge —
	// так требует ТЗ п.2.1) — принимается, отпечаток обновляется.
	e.retire(sp)
	sp2 := e.createSpawn(t, "player-1", 1)
	_, ch, _ := e.ch.IssueOut(challenge.KindAttestation, "player-1", sp2.ID, "")
	chBytes, _ := hex.DecodeString(ch.ChallengeHex)
	other := e.ca.Issue(testtee.Options{Challenge: chBytes}) // тот же корень/APK, другой TEE-ключ
	trace := testtee.Walk(sp2.Point, 32, 1.5)
	traceHash := testtee.WalkTraceHash(trace)
	proof := other.Proof(ch.ChallengeID, ch.ChallengeHex, sp2.ID+"|"+traceHash)
	last := trace[len(trace)-1]
	req := Request{
		SpawnID: sp2.ID, Point: model.GeoPoint{Lat: last.Lat, Lng: last.Lng},
		ChallengeID: ch.ChallengeID, DeviceAtt: &proof,
		SensorTrace: trace, TraceHash: traceHash,
	}
	// Симулируем реальную ходьбу между осколками: последняя подтверждённая
	// позиция — 5 минут назад (иначе анти-телепорт отклонит мгновенный прыжок).
	e.cc.RememberLocation("player-1", model.GeoPoint{Lat: last.Lat, Lng: last.Lng}, 8, time.Now().Add(-5*time.Minute))
	res2, err := e.svc.Submit("player-1", req, "ip")
	if err != nil {
		t.Fatalf("свежая TEE-аттестация должна приниматься: %v", err)
	}
	u, _ = e.st.UserByID("player-1")
	if u.DeviceKeyFP == fp1 || u.DeviceKeyFP != res2.Attestation.DeviceKeyFP {
		t.Fatalf("device_key_fp не обновился: %q vs %q", u.DeviceKeyFP, res2.Attestation.DeviceKeyFP)
	}
}

// flagger is wired inside the service; test the threshold helper too.
func TestFlaggerThreshold(t *testing.T) {
	u := &model.User{ID: "u", Flags: []string{}}
	f := anticheat.NewFlagger(nil)
	f.AddFlag(u, "mock_location")
	f.AddFlag(u, "teleport")
	if u.ShadowBan {
		t.Fatal("2 флага — ещё не бан")
	}
	f.AddFlag(u, "replay")
	if !u.ShadowBan || u.AttemptFlags != 3 {
		t.Fatalf("3 флага → бан: %d %v", u.AttemptFlags, u.Flags)
	}
	// Malicious-классификация.
	for _, code := range []string{"trace_incomplete_not_allowed", "mock_location", "foreign_spawn",
		"bad_device_attestation", "sensors_static", "teleport", "replay"} {
		if !Malicious(&Error{Code: code}) {
			t.Fatalf("%s должен быть malicious", code)
		}
	}
	for _, code := range []string{"too_far", "gps_inaccurate", "trace_timing", "rate_limited",
		"point_mismatch", "impossible_speed", "no_movement"} {
		if Malicious(&Error{Code: code}) {
			t.Fatalf("%s НЕ должен быть malicious (полевой баг: шум GPS не должен банить)", code)
		}
	}
}
