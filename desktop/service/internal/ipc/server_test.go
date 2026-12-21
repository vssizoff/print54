package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"printsystem/contracts"
	"printsystem/desktop/service/internal/adapter"
	"printsystem/desktop/service/internal/config"
	"printsystem/desktop/service/internal/queue"
	"printsystem/desktop/service/pkg/ipcclient"
)

type testAdapter struct{ caps contracts.PrinterCapabilities }

func newTestCaps() contracts.PrinterCapabilities {
	caps := contracts.PrinterCapabilities{
		SchemaVersion: 1, Adapter: "fake-cups",
		Defaults: contracts.CapabilityDefaults{Copies: 1, Orientation: "auto", Duplex: "one-sided", ColorMode: "monochrome", MediaSizeID: "iso_a4_210x297mm", Scaling: "actual", NUp: 1},
		Standard: contracts.StandardCapabilities{
			MediaSizes:  []contracts.MediaSize{{ID: "iso_a4_210x297mm", Label: "A4"}},
			DuplexModes: []string{"one-sided"}, ColorModes: []string{"monochrome"},
			MaxCopies: 99, NUpValues: []int{1}, Orientations: []string{"auto", "portrait"},
			Scalings: []string{"actual"},
		},
		VendorOptions: []contracts.VendorOptionSchema{},
	}
	caps.Seal()
	return caps
}

func (a testAdapter) Name() string { return "fake-cups" }
func (a testAdapter) ListPrinters(context.Context) ([]adapter.PrinterInfo, error) {
	return []adapter.PrinterInfo{{OSPrinterKey: "cups:TestQueue", SystemName: "TestQueue", Description: "Test Queue", State: contracts.PrinterReady}}, nil
}
func (a testAdapter) GetCapabilities(context.Context, string) (contracts.PrinterCapabilities, error) {
	return a.caps, nil
}
func (a testAdapter) GetPrinterStatus(context.Context, string) (contracts.PrinterState, error) {
	return contracts.PrinterReady, nil
}
func (a testAdapter) Submit(context.Context, adapter.Submission) (string, error) {
	return "", fmt.Errorf("not used in IPC test")
}
func (a testAdapter) GetJobStatus(context.Context, string, string) (adapter.JobStatus, error) {
	return adapter.JobStatus{State: adapter.JobQueued}, nil
}
func (a testAdapter) Cancel(context.Context, string, string) error { return nil }

func TestIPCStatusPrintersAndErrors(t *testing.T) {
	dir := t.TempDir()
	paths := config.Paths{
		DataDir: dir, ConfigPath: filepath.Join(dir, "agent.json"), FilesDir: filepath.Join(dir, "files"),
		DBPath: filepath.Join(dir, "queue.db"), SocketPath: filepath.Join(dir, "print.sock"),
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	eng, err := queue.New(paths, testAdapter{caps: newTestCaps()}, log)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	srv, err := NewServer(eng, paths.SocketPath, log)
	if err != nil {
		t.Fatalf("ipc server: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(srv.Close)

	client := ipcclient.New(paths.SocketPath)
	client.Timeout = 5 * time.Second

	var st queue.StatusDTO
	if err := client.Call("status", nil, &st); err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.Enrolled || st.State != "not_enrolled" || st.Platform == "" {
		t.Fatalf("unexpected status: %+v", st)
	}

	var printers []queue.PrinterInfoView
	if err := client.Call("printers.refresh", nil, &printers); err != nil {
		t.Fatalf("refresh printers: %v", err)
	}
	if len(printers) != 1 || printers[0].Published || printers[0].SystemName != "TestQueue" {
		t.Fatalf("unexpected printers: %+v", printers)
	}
	if err := client.Call("printers.set_published", map[string]any{"os_printer_key": "cups:TestQueue", "published": true}, &printers); err != nil {
		t.Fatalf("set published: %v", err)
	}
	if !printers[0].Published {
		t.Fatalf("printer not published: %+v", printers[0])
	}
	if err := client.Call("printers.rename", map[string]any{"os_printer_key": "cups:TestQueue", "display_name": "Ресепшн"}, &printers); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if printers[0].DisplayName != "Ресепшн" {
		t.Fatalf("display name not saved: %+v", printers[0])
	}

	var ev queue.EventsPollResult
	if err := client.Call("events.poll", map[string]any{"cursor": 0}, &ev); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if ev.Events == nil {
		t.Fatalf("events must be an empty array, not nil")
	}

	err = client.Call("no.such.method", nil, nil)
	if ipcclient.ErrorCode(err) != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND for unknown method, got %v", err)
	}
	err = client.Call("jobs.get", map[string]any{"job_id": "missing"}, nil)
	if ipcclient.ErrorCode(err) != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND for missing job, got %v", err)
	}
	err = client.Call("jobs.save_settings", map[string]any{"settings": "bad"}, nil)
	if ipcclient.ErrorCode(err) != "VALIDATION_ERROR" {
		t.Fatalf("expected VALIDATION_ERROR for bad params, got %v", err)
	}
}

func TestIPCEnrollAndQueueEmpty(t *testing.T) {
	now := time.Now().UTC()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/device/enroll" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["token"] != "one-time" || req["credential"] == "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"INVALID_TOKEN","message":"bad token"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pc_id": "pc-ipc", "server_time": now, "heartbeat_interval": "15s", "connection_lease": "45s",
			"lease_until": now.Add(45 * time.Second), "sync_cursor": 0,
		})
	}))
	t.Cleanup(ts.Close)

	dir := t.TempDir()
	paths := config.Paths{
		DataDir: dir, ConfigPath: filepath.Join(dir, "agent.json"), FilesDir: filepath.Join(dir, "files"),
		DBPath: filepath.Join(dir, "queue.db"), SocketPath: filepath.Join(dir, "print.sock"),
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	eng, err := queue.New(paths, testAdapter{caps: newTestCaps()}, log)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	srv, err := NewServer(eng, paths.SocketPath, log)
	if err != nil {
		t.Fatalf("ipc server: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(srv.Close)

	client := ipcclient.New(paths.SocketPath)
	client.Timeout = 5 * time.Second

	var st queue.StatusDTO
	err = client.Call("enroll", map[string]any{"server_url": ts.URL, "token": "wrong", "display_name": "PC"}, &st)
	if ipcclient.ErrorCode(err) != "INVALID_TOKEN" {
		t.Fatalf("expected INVALID_TOKEN, got %v", err)
	}
	if err := client.Call("enroll", map[string]any{"server_url": ts.URL, "token": "one-time", "display_name": "Ресепшн"}, &st); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if !st.Enrolled || st.PCID != "pc-ipc" || st.DisplayName != "Ресепшн" {
		t.Fatalf("unexpected enrolled status: %+v", st)
	}
	if st.State == "not_enrolled" {
		t.Fatalf("unexpected state: %s", st.State)
	}
	// Credential must never be exposed via status DTO.
	raw, _ := json.Marshal(st)
	var asMap map[string]any
	_ = json.Unmarshal(raw, &asMap)
	if _, ok := asMap["credential"]; ok {
		t.Fatalf("credential leaked in status DTO")
	}
	var list []queue.JobView
	if err := client.Call("jobs.queue", nil, &list); err != nil {
		t.Fatalf("queue: %v", err)
	}
	if list == nil || len(list) != 0 {
		t.Fatalf("expected empty non-nil queue, got %#v", list)
	}
}
