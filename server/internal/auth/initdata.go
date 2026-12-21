// Package auth implements Telegram Mini App initData verification, signed
// Mini App access tokens and user authorization/administration services.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// InitDataUser is the trusted Telegram user object extracted from verified initData.
type InitDataUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

// VerifyInitData verifies Telegram WebApp initData per the official HMAC scheme.
// It never trusts client-provided identity outside verified initData.
func VerifyInitData(initData, botToken string, maxAge time.Duration, now time.Time) (InitDataUser, time.Time, error) {
	if strings.TrimSpace(initData) == "" {
		return InitDataUser{}, time.Time{}, errors.New("empty initData")
	}
	if botToken == "" {
		return InitDataUser{}, time.Time{}, errors.New("bot token is not configured")
	}
	vals, err := url.ParseQuery(initData)
	if err != nil {
		return InitDataUser{}, time.Time{}, fmt.Errorf("parse initData: %w", err)
	}
	gotHash := vals.Get("hash")
	if gotHash == "" {
		return InitDataUser{}, time.Time{}, errors.New("missing hash")
	}
	// Build data_check_string: all fields except hash, sorted by key.
	keys := make([]string, 0, len(vals))
	for k := range vals {
		if k == "hash" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(vals.Get(k))
	}
	secret := hmacSHA256([]byte("WebAppData"), []byte(botToken))
	mac := hmacSHA256(secret, []byte(sb.String()))
	expected := hex.EncodeToString(mac)
	if !hmac.Equal([]byte(strings.ToLower(gotHash)), []byte(expected)) {
		return InitDataUser{}, time.Time{}, errors.New("invalid initData signature")
	}
	authDateUnix, err := strconv.ParseInt(vals.Get("auth_date"), 10, 64)
	if err != nil || authDateUnix <= 0 {
		return InitDataUser{}, time.Time{}, errors.New("missing or invalid auth_date")
	}
	authDate := time.Unix(authDateUnix, 0).UTC()
	if authDate.After(now.Add(30 * time.Second)) {
		return InitDataUser{}, time.Time{}, errors.New("auth_date is in the future")
	}
	if maxAge > 0 && now.Sub(authDate) > maxAge {
		return InitDataUser{}, time.Time{}, errors.New("initData is expired")
	}
	userRaw := vals.Get("user")
	if userRaw == "" {
		return InitDataUser{}, time.Time{}, errors.New("missing user")
	}
	var u InitDataUser
	if err := json.Unmarshal([]byte(userRaw), &u); err != nil {
		return InitDataUser{}, time.Time{}, errors.New("invalid user JSON")
	}
	if u.ID <= 0 {
		return InitDataUser{}, time.Time{}, errors.New("invalid user id")
	}
	return u, authDate, nil
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

// SignInitDataForTest is a helper for tests and local tooling to produce a
// valid initData string. It must never be used for authorization decisions.
func SignInitDataForTest(botToken string, user InitDataUser, authDate time.Time) (string, error) {
	ub, err := json.Marshal(user)
	if err != nil {
		return "", err
	}
	params := map[string]string{
		"auth_date": strconv.FormatInt(authDate.Unix(), 10),
		"query_id":  "AAHdF6IQAAAAAN0XohDhrOrc",
		"user":      string(ub),
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(params[k])
	}
	secret := hmacSHA256([]byte("WebAppData"), []byte(botToken))
	mac := hmacSHA256(secret, []byte(sb.String()))
	q := url.Values{}
	for k, v := range params {
		q.Set(k, v)
	}
	q.Set("hash", hex.EncodeToString(mac))
	return q.Encode(), nil
}
