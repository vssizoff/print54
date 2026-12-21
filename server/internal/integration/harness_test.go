package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/contracts"
	"printsystem/server/internal/auth"
	"printsystem/server/internal/config"
	"printsystem/server/internal/db"
	"printsystem/server/internal/devices"
	"printsystem/server/internal/httpapi"
	"printsystem/server/internal/jobs"
	"printsystem/server/internal/printers"
	"printsystem/server/internal/storage"
	"printsystem/server/internal/telegram"
	"printsystem/server/internal/telegramoutbox"
)

const botToken = "123456:FAKE_BOT_TOKEN"

type fakeTG struct {
	mu        sync.Mutex
	calls     []map[string]any
	nextMsgID int64
	server    *httptest.Server
}

func newFakeTG(t *testing.T) *fakeTG {
	f := &fakeTG{nextMsgID: 1000}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var params map[string]any
		_ = json.Unmarshal(body, &params)
		path := r.URL.Path
		// method is the last path segment /bot<token>/<method>
		parts := strings.Split(strings.Trim(path, "/"), "/")
		method := parts[len(parts)-1]
		f.mu.Lock()
		if method != "getUpdates" {
			f.calls = append(f.calls, map[string]any{"method": method, "params": params})
		}
		f.nextMsgID++
		msgID := f.nextMsgID
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "sendMessage":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": msgID, "chat": map[string]any{"id": params["chat_id"]}, "text": params["text"]}})
		case "editMessageText", "answerCallbackQuery":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{}})
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeTG) take() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

type harness struct {
	t        *testing.T
	pool     *pgxpool.Pool
	store    *storage.Store
	cfg      config.Config
	srv      *httptest.Server
	jobsSvc  *jobs.Service
	devSvc   *devices.Service
	printerS *printers.Service
	usersSvc *auth.Service
	outbox   *telegramoutbox.Outbox
	tg       *fakeTG
	now      time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect db: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	_, err = pool.Exec(ctx, `TRUNCATE print_job_events, print_attempts, print_jobs, user_printer_preferences,
		device_outbox_events, device_inbound_events, telegram_media_groups, telegram_outbox,
		device_enrollment_tokens, printers, print_nodes, processed_telegram_updates, file_cleanup,
		system_settings, users RESTART IDENTITY CASCADE`)
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
	storeRoot := t.TempDir()
	store, err := storage.New(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg, err = cfg.Finalize()
	if err != nil {
		t.Fatal(err)
	}
	cfg.BotToken = botToken
	cfg.SessionSecret = "integration-test-secret"
	cfg.DatabaseURL = dsn
	cfg.Telegram.AdminIDs = []int64{1}
	cfg.Storage.Root = storeRoot
	cfg.ConnectionLease = 45 * time.Second
	cfg.Heartbeat = 15 * time.Second
	cfg.ConverterTimeout = 30 * time.Second

	// Mini App dir with a stub index.html.
	miniDir := t.TempDir()
	if err := os.WriteFile(miniDir+"/index.html", []byte("<html>mini</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Server.MiniAppDir = miniDir

	tg := newFakeTG(t)
	client := telegram.NewClient(tg.server.URL, tg.server.URL, botToken)
	outbox := telegramoutbox.New(pool, client, nil)
	usersSvc := auth.NewService(pool, cfg.Telegram.AdminIDs)
	if err := usersSvc.InitSettings(ctx, false, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	hub := httpapi.NewHub()
	devSvc := devices.New(pool, cfg.Telegram.AdminIDs, 24*time.Hour, cfg.ConnectionLease, cfg.Heartbeat)
	devSvc.SetEventHook(func(pcID string, evt contracts.DeviceEvent) { hub.Publish(pcID, evt) })
	printerSvc := printers.New(pool)
	jobsSvc := jobs.New(pool, jobs.Options{
		Store: store, Outbox: outbox, Devices: devSvc, Printers: printerSvc, PublicURL: "http://localhost:8080",
		Expiration: 7 * 24 * time.Hour, Warning: 24 * time.Hour, History: 90 * 24 * time.Hour, Lease: cfg.ConnectionLease,
	})
	tokens := auth.NewTokenManager(cfg.SessionSecret, 10*time.Minute)
	apiSrv := httpapi.New(httpapi.Deps{
		Config: cfg, Pool: pool, Store: store, Tokens: tokens, Users: usersSvc,
		Devices: devSvc, Printers: printerSvc, Jobs: jobsSvc, Outbox: outbox, Hub: hub,
	})
	srv := httptest.NewServer(apiSrv.Handler())
	t.Cleanup(srv.Close)
	return &harness{
		t: t, pool: pool, store: store, cfg: cfg, srv: srv, jobsSvc: jobsSvc, devSvc: devSvc,
		printerS: printerSvc, usersSvc: usersSvc, outbox: outbox, tg: tg, now: time.Now().UTC(),
	}
}

type resp struct {
	Status int
	Body   []byte
	Header http.Header
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Body, &m); err != nil {
		t.Fatalf("decode json (status %d): %v body=%s", r.Status, err, string(r.Body))
	}
	return m
}

func (h *harness) do(method, path string, body any, headers map[string]string) resp {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return resp{Status: res.StatusCode, Body: data, Header: res.Header}
}

func (h *harness) userHeaders(uid int64) map[string]string {
	h.t.Helper()
	raw, err := auth.SignInitDataForTest(botToken, auth.InitDataUser{ID: uid, FirstName: fmt.Sprintf("User%d", uid), Username: fmt.Sprintf("user%d", uid)}, time.Now().UTC())
	if err != nil {
		h.t.Fatal(err)
	}
	r := h.do("POST", "/api/v1/miniapp/auth", map[string]any{"init_data": raw}, nil)
	if r.Status != 200 {
		h.t.Fatalf("auth failed: %d %s", r.Status, string(r.Body))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	_ = json.Unmarshal(r.Body, &out)
	if out.AccessToken == "" || out.ExpiresIn != 600 {
		h.t.Fatalf("unexpected auth response: %s", string(r.Body))
	}
	return map[string]string{"Authorization": "Bearer " + out.AccessToken}
}

type deviceEnv struct {
	pcID   string
	cred   string
	header map[string]string
}

func (h *harness) enrollDevice() deviceEnv {
	h.t.Helper()
	tok, _, err := h.devSvc.CreateEnrollmentToken(context.Background(), 1, time.Now().UTC())
	if err != nil {
		h.t.Fatal(err)
	}
	cred := "device-credential-" + strings.Repeat("x", 40)
	r := h.do("POST", "/api/v1/device/enroll", map[string]any{
		"token": tok, "platform": "linux", "hostname": "office-pc", "os_release": "CachyOS", "agent_version": "0.1.0", "credential": cred,
	}, nil)
	if r.Status != 200 {
		h.t.Fatalf("enroll failed: %d %s", r.Status, string(r.Body))
	}
	m := r.json(h.t)
	pcID := m["pc_id"].(string)
	// Reusing the token must fail.
	r2 := h.do("POST", "/api/v1/device/enroll", map[string]any{"token": tok, "platform": "linux", "hostname": "x", "credential": cred}, nil)
	if r2.Status != 401 {
		h.t.Fatalf("token reuse must fail, got %d %s", r2.Status, string(r2.Body))
	}
	return deviceEnv{pcID: pcID, cred: cred, header: map[string]string{"X-PC-ID": pcID, "X-PC-Credential": cred}}
}

func testCapabilities() contracts.PrinterCapabilities {
	qualityDefault := "normal"
	caps := contracts.PrinterCapabilities{
		SchemaVersion: 1,
		Adapter:       "linux-cups",
		Defaults: contracts.CapabilityDefaults{
			Copies: 1, Duplex: "one-sided", ColorMode: "monochrome", MediaSizeID: "iso_a4_210x297mm",
			QualityID: &qualityDefault, Scaling: "actual", NUp: 1,
		},
		Standard: contracts.StandardCapabilities{
			MediaSizes: []contracts.MediaSize{
				{ID: "iso_a4_210x297mm", Label: "A4", WidthUM: 210000, HeightUM: 297000},
				{ID: "iso_a5_148x210mm", Label: "A5", WidthUM: 148000, HeightUM: 210000},
			},
			DuplexModes:  []string{"one-sided", "two-sided-long-edge"},
			ColorModes:   []string{"monochrome", "color"},
			Qualities:    []contracts.OptionValue{{ID: "normal", Label: "Normal"}, {ID: "high", Label: "High"}},
			Orientations: []string{"auto", "portrait", "landscape"},
			Scalings:     []string{"actual", "fit"},
			MaxCopies:    99,
			NUpValues:    []int{1, 2, 4},
		},
		VendorOptions: []contracts.VendorOptionSchema{
			{ID: "vendor.eco_mode", Label: "Экономия тонера", Type: "boolean", Default: false, Advanced: true, Available: true, Editable: true},
		},
	}
	caps.Seal()
	return caps
}

func (h *harness) registerPrinter(dev deviceEnv, published bool, caps contracts.PrinterCapabilities) (printerID, capsHash string) {
	h.t.Helper()
	r := h.do("POST", "/api/v1/device/printers/sync", map[string]any{
		"printers": []map[string]any{{
			"os_printer_key": "cups:DCP-T510W", "system_name": "DCP-T510W", "display_name": "Принтер кабинета",
			"published": published, "installed": true, "os_state": "idle", "capabilities": caps,
		}},
	}, dev.header)
	if r.Status != 200 {
		h.t.Fatalf("printer sync failed: %d %s", r.Status, string(r.Body))
	}
	var out struct {
		Printers []struct {
			PrinterID        string `json:"printer_id"`
			CapabilitiesHash string `json:"capabilities_hash"`
		} `json:"printers"`
	}
	_ = json.Unmarshal(r.Body, &out)
	if len(out.Printers) != 1 {
		h.t.Fatalf("unexpected printer sync response: %s", string(r.Body))
	}
	return out.Printers[0].PrinterID, out.Printers[0].CapabilitiesHash
}

func (h *harness) createJob(uid int64, name string, pageCount int) contracts.Job {
	h.t.Helper()
	src := []byte("source document content for " + name)
	pdf := []byte("%PDF-1.4\n% fake normalized pdf for tests " + name + "\n%%EOF\n")
	sumSrc := sha256.Sum256(src)
	sumPDF := sha256.Sum256(pdf)
	job, err := h.jobsSvc.Create(context.Background(), jobs.CreateInput{
		UserID: uid, ChatID: uid, SourceFilename: name, SourceMIME: "application/pdf",
		SourceData: src, PDF: pdf, PageCount: pageCount,
		SourceSHA256: hex.EncodeToString(sumSrc[:]), PDFSHA256: hex.EncodeToString(sumPDF[:]),
	})
	if err != nil {
		h.t.Fatalf("create job: %v", err)
	}
	return job
}

func defaultSettings(caps contracts.PrinterCapabilities) contracts.PrintSettings {
	return contracts.DefaultSettingsForCapabilities(caps)
}

func (h *harness) configureJob(userHdr map[string]string, jobID, printerID, capsHash string, caps contracts.PrinterCapabilities, mutate func(*contracts.PrintSettings)) contracts.Job {
	h.t.Helper()
	s := defaultSettings(caps)
	if mutate != nil {
		mutate(&s)
	}
	r := h.do("PUT", "/api/v1/miniapp/jobs/"+jobID+"/settings", map[string]any{
		"expected_revision": 1, "printer_id": printerID, "capabilities_hash": capsHash, "settings": s,
	}, userHdr)
	if r.Status != 200 {
		h.t.Fatalf("update settings failed: %d %s", r.Status, string(r.Body))
	}
	view := r.json(h.t)
	rev := int64(view["revision"].(float64))
	r = h.do("POST", "/api/v1/miniapp/jobs/"+jobID+"/confirm", map[string]any{
		"expected_revision": rev, "idempotency_key": "confirm-" + jobID,
	}, userHdr)
	if r.Status != 200 {
		h.t.Fatalf("confirm failed: %d %s", r.Status, string(r.Body))
	}
	view = r.json(h.t)
	var out contracts.Job
	raw, _ := json.Marshal(view["job"])
	_ = json.Unmarshal(raw, &out)
	return out
}

func (h *harness) drainOutbox() {
	h.t.Helper()
	for i := 0; i < 20; i++ {
		n, err := h.outbox.ProcessOnce(context.Background())
		if err != nil {
			h.t.Fatalf("outbox: %v", err)
		}
		if n == 0 {
			return
		}
	}
}

func (h *harness) expectError(r resp, status int, code string) {
	h.t.Helper()
	if r.Status != status {
		h.t.Fatalf("expected status %d (%s), got %d: %s", status, code, r.Status, string(r.Body))
	}
	m := r.json(h.t)
	e, _ := m["error"].(map[string]any)
	if e == nil || e["code"] != code {
		h.t.Fatalf("expected error code %s, got %s", code, string(r.Body))
	}
	if e["request_id"] == "" {
		h.t.Fatalf("missing request_id in error: %s", string(r.Body))
	}
}
