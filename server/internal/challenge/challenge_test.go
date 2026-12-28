package challenge

import (
	"errors"
	"testing"
	"time"
)

func newID() string { return "ch-" + time.Now().Format("150405.000000000") }

func TestIssueAndConsume(t *testing.T) {
	st := NewMemStore()
	svc := NewService(st, newID).WithTTL(60 * time.Second)
	_, issued, err := svc.IssueOut(KindAttestation, "user-1", "spawn-1", "")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if len(issued.ChallengeHex) != 32 {
		t.Fatalf("challenge_hex: %s", issued.ChallengeHex)
	}
	ch, err := svc.ConsumeValid(issued.ChallengeID, KindAttestation, "user-1", "spawn-1")
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if ch.Nonce != issued.ChallengeHex {
		t.Fatal("nonce не совпадает с выданным")
	}
	// Повторное использование — отказ (одноразовость).
	if _, err := svc.ConsumeValid(issued.ChallengeID, KindAttestation, "user-1", "spawn-1"); !errors.Is(err, ErrUsed) {
		t.Fatalf("повтор: %v", err)
	}
}

func TestConsumeMismatch(t *testing.T) {
	svc := NewService(NewMemStore(), newID)
	_, issued, _ := svc.IssueOut(KindAttestation, "user-1", "spawn-1", "")
	if _, err := svc.ConsumeValid(issued.ChallengeID, KindAttestation, "user-2", "spawn-1"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("чужой user: %v", err)
	}
	_, issued2, _ := svc.IssueOut(KindAttestation, "user-1", "spawn-1", "")
	if _, err := svc.ConsumeValid(issued2.ChallengeID, KindAttestation, "user-1", "spawn-9"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("чужой spawn: %v", err)
	}
	_, issued3, _ := svc.IssueOut(KindDeviceProof, "user-1", "", "")
	if _, err := svc.ConsumeValid(issued3.ChallengeID, KindAttestation, "user-1", ""); !errors.Is(err, ErrKind) {
		t.Fatalf("чужой kind: %v", err)
	}
	// Чужой user не потребил challenge — он остался валидным для владельца.
	if _, err := svc.ConsumeValid(issued3.ChallengeID, KindDeviceProof, "user-1", ""); err != nil {
		t.Fatalf("после чужой попытки challenge должен остаться валидным: %v", err)
	}
}

func TestConsumeExpired(t *testing.T) {
	svc := NewService(NewMemStore(), newID).WithTTL(60 * time.Second)
	_, issued, _ := svc.IssueOut(KindRegister, "", "", "device-1")
	// Симулируем прошедшее время.
	svc.WithNow(func() time.Time { return time.Now().Add(2 * time.Minute) })
	if _, err := svc.ConsumeValid(issued.ChallengeID, KindRegister, "", ""); !errors.Is(err, ErrExpired) {
		t.Fatalf("истёкший: %v", err)
	}
}

func TestConsumeUnknown(t *testing.T) {
	svc := NewService(NewMemStore(), newID)
	if _, err := svc.ConsumeValid("no-such", KindRegister, "", ""); err == nil {
		t.Fatal("неизвестный id должен давать ошибку")
	}
}
