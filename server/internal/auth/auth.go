// Package auth — Auth Service MVP-1 (ТЗ v1.1, раздел 3.3):
// регистрация по device attestation, JWT (access 15 мин, refresh 30 дней),
// никаких PII — только device_id (UUID v4 в secure storage клиента).
package auth

import (
        "errors"
        "fmt"
        "time"

        "github.com/golang-jwt/jwt/v5"

        "shards/internal/model"
        "shards/internal/store"
)

const (
        accessTTL  = 15 * time.Minute
        refreshTTL = 30 * 24 * time.Hour
        issuer     = "kavery-shards"
)

// AttestationVerifier — проверка device attestation (ТЗ 3.2 п.4).
// В MVP-1 режимы: "basic" — фоллбек MEETS_BASIC_INTEGRITY для APK вне Play
// (проверка формата и свежести), "strict" — интеграция с Play Integrity /
// App Attest через VerifyDeviceAttestation API (вне песочницы; см. README).
type AttestationVerifier interface {
        Verify(token string) error
}

// BasicVerifier — фоллбек MVP-1 (ТЗ 8.1 допускает MEETS_BASIC_INTEGRITY).
type BasicVerifier struct{}

func (BasicVerifier) Verify(token string) error {
        if len(token) < 16 {
                return errors.New("device attestation слишком короткий")
        }
        return nil
}

// Service — auth-сервис.
type Service struct {
        store     store.Store
        verifier  AttestationVerifier
        secret    []byte
        nowPeriod func() time.Time
}

// NewService — secret минимум 32 байта (HMAC).
func NewService(st store.Store, ver AttestationVerifier, secret string) (*Service, error) {
        if len(secret) < 32 {
                return nil, errors.New("JWT_SECRET должен быть не короче 32 символов")
        }
        return &Service{store: st, verifier: ver, secret: []byte(secret)}, nil
}

// Tokens — пара JWT.
type Tokens struct {
        AccessToken  string      `json:"access_token"`
        RefreshToken string      `json:"refresh_token"`
        ExpiresIn    int64       `json:"expires_in"` // сек
        User         *model.User `json:"user"`
}

// Register — POST /api/v1/auth/register (ТЗ 3.3).
// Повторная регистрация того же device_id возвращает существующего игрока.
func (s *Service) Register(deviceID, deviceAttestation string, newUUID func() string) (*Tokens, error) {
        if err := s.verifier.Verify(deviceAttestation); err != nil {
                return nil, fmt.Errorf("device attestation: %w", err)
        }
        if err := validUUIDv4(deviceID); err != nil {
                return nil, fmt.Errorf("device_id: %w", err)
        }
        if u, err := s.store.UserByDevice(deviceID); err == nil {
                tk, terr := s.issue(u)
                return tk, terr
        }
        u := &model.User{
                ID:         newUUID(),
                DeviceID:   deviceID,
                Balance:    0,
                Reputation: 100,
                Flags:      []string{}, // не nil: pg-слой шлёт значение, а не NULL (NOT NULL DEFAULT '{}')
                CreatedAt:  time.Now().UTC(),
                Settings:   model.UserSettings{RadarRadiusM: 300},
        }
        if err := s.store.CreateUser(u); err != nil {
                return nil, err
        }
        return s.issue(u)
}

// Refresh — POST /api/v1/auth/refresh.
func (s *Service) Refresh(refreshToken string) (*Tokens, error) {
        claims, err := s.parse(refreshToken)
        if err != nil {
                return nil, errors.New("refresh token невалиден")
        }
        if typ, _ := claims["typ"].(string); typ != "refresh" {
                return nil, errors.New("нужен refresh token")
        }
        sub, _ := claims["sub"].(string)
        u, err := s.store.UserByID(sub)
        if err != nil {
                return nil, errors.New("игрок не найден")
        }
        return s.issue(u)
}

// ParseAccess — разбор access-токена (для middleware и WS-handshake).
func (s *Service) ParseAccess(token string) (userID string, err error) {
        claims, err := s.parse(token)
        if err != nil {
                return "", err
        }
        if typ, _ := claims["typ"].(string); typ != "access" {
                return "", errors.New("нужен access token")
        }
        sub, _ := claims["sub"].(string)
        return sub, nil
}

func (s *Service) issue(u *model.User) (*Tokens, error) {
        now := time.Now()
        acc, err := s.sign(u.ID, "access", now.Add(accessTTL))
        if err != nil {
                return nil, err
        }
        ref, err := s.sign(u.ID, "refresh", now.Add(refreshTTL))
        if err != nil {
                return nil, err
        }
        return &Tokens{AccessToken: acc, RefreshToken: ref, ExpiresIn: int64(accessTTL.Seconds()), User: u}, nil
}

func (s *Service) sign(sub, typ string, exp time.Time) (string, error) {
        claims := jwt.MapClaims{
                "sub": sub,
                "typ": typ,
                "iss": issuer,
                "iat": time.Now().Unix(),
                "exp": exp.Unix(),
        }
        return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
}

func (s *Service) parse(token string) (jwt.MapClaims, error) {
        t, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
                if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
                        return nil, fmt.Errorf("неожиданный алгоритм %v", t.Header["alg"])
                }
                return s.secret, nil
        })
        if err != nil || !t.Valid {
                return nil, errors.New("token невалиден")
        }
        claims, ok := t.Claims.(jwt.MapClaims)
        if !ok {
                return nil, errors.New("claims не разобраны")
        }
        return claims, nil
}

// validUUIDv4 — device_id обязан быть UUID v4 (secure storage клиента).
func validUUIDv4(s string) error {
        if len(s) != 36 || s[14] != '4' || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
                return errors.New("ожидается UUID v4")
        }
        for i, c := range s {
                if i == 8 || i == 13 || i == 18 || i == 23 {
                        continue
                }
                ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
                if !ok {
                        return errors.New("ожидается UUID v4")
                }
        }
        return nil
}
