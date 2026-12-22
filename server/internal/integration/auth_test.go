package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"printsystem/contracts"
	"printsystem/server/internal/auth"
)

func miniappToken(t *testing.T, h *harness, uid int64) (int, []byte, string) {
	t.Helper()
	raw, err := auth.SignInitDataForTest(botToken, auth.InitDataUser{
		ID: uid, FirstName: fmt.Sprintf("User%d", uid), Username: fmt.Sprintf("user%d", uid),
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	r := h.do("POST", "/api/v1/miniapp/auth", map[string]any{"init_data": raw}, nil)
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if r.Status == 200 {
		if err := json.Unmarshal(r.Body, &out); err != nil {
			t.Fatalf("decode miniapp auth: %v body=%s", err, string(r.Body))
		}
	}
	return r.Status, r.Body, out.AccessToken
}

func TestAuthorizationToggleRevokesOnlyAutoApprovedUsers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Start with authorization enabled: new non-admin users become pending.
	approved, revoked, err := h.usersSvc.SetAuthorizationEnabled(ctx, 1, true, now)
	if err != nil {
		t.Fatalf("enable auth: %v", err)
	}
	if approved != 0 || revoked != 0 {
		t.Fatalf("unexpected counts on first enable: approved=%d revoked=%d", approved, revoked)
	}

	syncUser := func(id int64) contracts.User {
		t.Helper()
		u, _, err := h.usersSvc.SyncTelegramUser(ctx, auth.TelegramProfile{
			ID: id, Username: fmt.Sprintf("user%d", id), FirstName: fmt.Sprintf("User%d", id),
		}, now)
		if err != nil {
			t.Fatalf("sync user %d: %v", id, err)
		}
		return u
	}

	// 200 will be approved manually, 201 stays pending until auth is disabled.
	if u := syncUser(200); u.Status != contracts.UserPending {
		t.Fatalf("user 200 should start pending, got %s", u.Status)
	}
	if u := syncUser(201); u.Status != contracts.UserPending {
		t.Fatalf("user 201 should start pending, got %s", u.Status)
	}
	if _, err := h.usersSvc.SetUserStatus(ctx, 1, 200, contracts.UserApproved, now); err != nil {
		t.Fatalf("manual approve 200: %v", err)
	}

	// 203 is blocked while auth is enabled and must stay blocked regardless.
	syncUser(203)
	if _, err := h.usersSvc.SetUserStatus(ctx, 1, 203, contracts.UserBlocked, now); err != nil {
		t.Fatalf("block 203: %v", err)
	}

	// Disabling auth used to fail with SQLSTATE 42P18 due to a misplaced $2
	// placeholder. It must succeed and auto-approve pending users.
	approved, revoked, err = h.usersSvc.SetAuthorizationEnabled(ctx, 1, false, now)
	if err != nil {
		t.Fatalf("disable auth: %v", err)
	}
	if approved != 1 || revoked != 0 {
		t.Fatalf("unexpected counts on disable: approved=%d revoked=%d", approved, revoked)
	}

	// New user while auth is disabled is automatically approved.
	if u := syncUser(202); u.Status != contracts.UserApproved {
		t.Fatalf("user 202 should be auto-approved while auth disabled, got %s", u.Status)
	}
	// An admin who first appears while auth is disabled is approved manually
	// by configuration, not auto-approved.
	if u := syncUser(1); u.Status != contracts.UserApproved {
		t.Fatalf("admin 1 should be approved, got %s", u.Status)
	}
	for _, id := range []int64{200, 201, 202} {
		u, err := h.usersSvc.GetUser(ctx, id)
		if err != nil || u.Status != contracts.UserApproved {
			t.Fatalf("user %d should be approved while auth disabled: user=%+v err=%v", id, u, err)
		}
	}

	// User 202 opens Mini App while authorization is disabled and receives a
	// session token that is still valid after re-enabling authorization.
	status, body, oldToken := miniappToken(t, h, 202)
	if status != 200 || oldToken == "" {
		t.Fatalf("miniapp auth while disabled: status=%d body=%s", status, string(body))
	}

	// Re-enabling auth revokes only users who were auto-approved (201, 202).
	// Manually approved 200, configured admin 1 and blocked 203 are untouched.
	approved, revoked, err = h.usersSvc.SetAuthorizationEnabled(ctx, 1, true, now)
	if err != nil {
		t.Fatalf("re-enable auth: %v", err)
	}
	if approved != 0 || revoked != 2 {
		t.Fatalf("unexpected counts on re-enable: approved=%d revoked=%d (want 0, 2)", approved, revoked)
	}
	wantStatus := map[int64]contracts.UserStatus{
		200: contracts.UserApproved,
		201: contracts.UserPending,
		202: contracts.UserPending,
		203: contracts.UserBlocked,
	}
	for id, want := range wantStatus {
		u, err := h.usersSvc.GetUser(ctx, id)
		if err != nil {
			t.Fatalf("get user %d: %v", id, err)
		}
		if u.Status != want {
			t.Fatalf("user %d status=%s, want %s", id, u.Status, want)
		}
	}

	// Auto-approved users lose bot/Mini App access: new auth is rejected as
	// pending and the previously issued token is rejected on every request.
	status, body, _ = miniappToken(t, h, 202)
	if status != 403 || !bytes.Contains(body, []byte("USER_PENDING")) {
		t.Fatalf("user 202 miniapp auth after enable should be USER_PENDING: status=%d body=%s", status, string(body))
	}
	status, body, _ = miniappToken(t, h, 201)
	if status != 403 || !bytes.Contains(body, []byte("USER_PENDING")) {
		t.Fatalf("user 201 miniapp auth after enable should be USER_PENDING: status=%d body=%s", status, string(body))
	}
	r := h.do("GET", "/api/v1/miniapp/jobs", nil, map[string]string{"Authorization": "Bearer " + oldToken})
	if r.Status != 403 || !bytes.Contains(r.Body, []byte("USER_PENDING")) {
		t.Fatalf("old token for 202 must be denied after enable: status=%d body=%s", r.Status, string(r.Body))
	}

	// Manually approved user 200 retains access after re-enabling.
	status, body, manualToken := miniappToken(t, h, 200)
	if status != 200 || manualToken == "" {
		t.Fatalf("manually approved user 200 should retain access: status=%d body=%s", status, string(body))
	}

	// Once 202 is manually approved, a later disable/enable cycle keeps 202
	// approved (only user 201 is auto-approved and revoked again).
	if _, err := h.usersSvc.SetUserStatus(ctx, 1, 202, contracts.UserApproved, now); err != nil {
		t.Fatalf("manual approve 202: %v", err)
	}
	status, _, _ = miniappToken(t, h, 202)
	if status != 200 {
		t.Fatalf("manually approved 202 should authenticate, got %d", status)
	}
	approved, _, err = h.usersSvc.SetAuthorizationEnabled(ctx, 1, false, now)
	if err != nil {
		t.Fatalf("disable auth second time: %v", err)
	}
	if approved != 1 {
		t.Fatalf("expected only pending 201 to be auto-approved, got %d", approved)
	}
	_, revoked, err = h.usersSvc.SetAuthorizationEnabled(ctx, 1, true, now)
	if err != nil {
		t.Fatalf("enable auth second time: %v", err)
	}
	if revoked != 1 {
		t.Fatalf("expected only auto-approved 201 to be revoked, got %d", revoked)
	}
	for id, want := range map[int64]contracts.UserStatus{
		1: contracts.UserApproved, 200: contracts.UserApproved, 201: contracts.UserPending,
		202: contracts.UserApproved, 203: contracts.UserBlocked,
	} {
		u, err := h.usersSvc.GetUser(ctx, id)
		if err != nil || u.Status != want {
			t.Fatalf("final status user %d=%s want %s (err=%v)", id, u.Status, want, err)
		}
	}
}
