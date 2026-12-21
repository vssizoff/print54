package auth

import (
	"testing"
	"time"
)

const testToken = "123456:TEST_TOKEN_FOR_UNIT_TESTS"

func TestVerifyInitDataValidAndTampered(t *testing.T) {
	now := time.Now().UTC()
	user := InitDataUser{ID: 42, FirstName: "Иван", Username: "ivan"}
	raw, err := SignInitDataForTest(testToken, user, now.Add(-30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	u, authDate, err := VerifyInitData(raw, testToken, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("valid initData rejected: %v", err)
	}
	if u.ID != 42 || u.FirstName != "Иван" || u.Username != "ivan" {
		t.Fatalf("unexpected user: %+v", u)
	}
	if now.Sub(authDate) < 25*time.Second || now.Sub(authDate) > 35*time.Second {
		t.Fatalf("unexpected auth_date %v", authDate)
	}

	// Wrong bot token must fail.
	if _, _, err := VerifyInitData(raw, "999:OTHER", 5*time.Minute, now); err == nil {
		t.Fatal("expected signature failure with wrong bot token")
	}
	// Tampered user field must fail.
	tampered := replaceOnce(raw, "ivan", "admin")
	if _, _, err := VerifyInitData(tampered, testToken, 5*time.Minute, now); err == nil {
		t.Fatal("expected signature failure for tampered initData")
	}
	// Expired auth_date must fail.
	old, _ := SignInitDataForTest(testToken, user, now.Add(-10*time.Minute))
	if _, _, err := VerifyInitData(old, testToken, 5*time.Minute, now); err == nil {
		t.Fatal("expected expiry failure")
	}
	// Empty/garbage must fail.
	for _, bad := range []string{"", "user=1&hash=deadbeef", "not a query"} {
		if _, _, err := VerifyInitData(bad, testToken, 5*time.Minute, now); err == nil {
			t.Fatalf("expected failure for %q", bad)
		}
	}
}

func replaceOnce(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}

func TestTokenManager(t *testing.T) {
	m := NewTokenManager("secret", 10*time.Minute)
	now := time.Now().UTC()
	tok, ttl, err := m.Issue(7, now)
	if err != nil || ttl != 600 {
		t.Fatalf("issue: %v ttl=%d", err, ttl)
	}
	uid, err := m.Parse(tok, now.Add(time.Minute))
	if err != nil || uid != 7 {
		t.Fatalf("parse: uid=%d err=%v", uid, err)
	}
	if _, err := m.Parse(tok, now.Add(11*time.Minute)); err == nil {
		t.Fatal("expired token accepted")
	}
	if _, err := m.Parse(tok+"x", now); err == nil {
		t.Fatal("tampered token accepted")
	}
	if _, err := m.Parse("garbage", now); err == nil {
		t.Fatal("garbage token accepted")
	}
}
