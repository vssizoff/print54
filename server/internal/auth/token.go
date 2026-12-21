package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type tokenPayload struct {
	Sub int64  `json:"sub"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
	Typ string `json:"typ"`
}

// TokenManager issues and verifies short-lived Mini App access tokens.
type TokenManager struct {
	secret []byte
	ttl    time.Duration
}

func NewTokenManager(secret string, ttl time.Duration) *TokenManager {
	return &TokenManager{secret: []byte(secret), ttl: ttl}
}

func (m *TokenManager) TTL() time.Duration { return m.ttl }

func (m *TokenManager) Issue(userID int64, now time.Time) (string, int64, error) {
	if userID <= 0 {
		return "", 0, errors.New("invalid user id")
	}
	exp := now.Add(m.ttl)
	payload := tokenPayload{Sub: userID, Iat: now.Unix(), Exp: exp.Unix(), Typ: "miniapp"}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", 0, err
	}
	p := base64.RawURLEncoding.EncodeToString(b)
	sig := m.sign(p)
	return p + "." + sig, int64(m.ttl.Seconds()), nil
}

func (m *TokenManager) Parse(token string, now time.Time) (int64, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return 0, errors.New("malformed token")
	}
	expected := m.sign(parts[0])
	if !hmac.Equal([]byte(parts[1]), []byte(expected)) {
		return 0, errors.New("invalid token signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return 0, errors.New("invalid token payload")
	}
	var payload tokenPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0, errors.New("invalid token payload")
	}
	if payload.Typ != "miniapp" || payload.Sub <= 0 || now.Unix() >= payload.Exp {
		return 0, errors.New("token expired or invalid")
	}
	return payload.Sub, nil
}

func (m *TokenManager) sign(payload string) string {
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
