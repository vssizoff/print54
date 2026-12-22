package integration

import (
	"context"
	"encoding/json"
	"testing"

	"printsystem/contracts"
)

func TestUnusablePrinterCapabilitiesAreNotPublished(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	dev := h.enrollDevice()
	caps := testCapabilities()
	printerID, _ := h.registerPrinter(dev, true, caps)
	userHdr := h.userHeaders(100)

	listPrinters := func() int {
		t.Helper()
		r := h.do("GET", "/api/v1/miniapp/printers", nil, userHdr)
		if r.Status != 200 {
			t.Fatalf("list printers: %d %s", r.Status, string(r.Body))
		}
		var out struct {
			Items []map[string]any `json:"items"`
		}
		_ = json.Unmarshal(r.Body, &out)
		return len(out.Items)
	}
	if got := listPrinters(); got != 1 {
		t.Fatalf("expected usable published printer, got %d", got)
	}

	// A device sync carrying an empty capability snapshot must not be able to
	// publish the queue even if it asks for published=true.
	r := h.do("POST", "/api/v1/device/printers/sync", map[string]any{
		"printers": []map[string]any{{
			"os_printer_key": "cups:DCP-T510W", "system_name": "DCP-T510W", "display_name": "Принтер кабинета",
			"published": true, "installed": true, "os_state": "idle", "capabilities": contracts.PrinterCapabilities{},
		}},
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("sync unusable capabilities: %d %s", r.Status, string(r.Body))
	}
	var synced struct {
		Printers []struct {
			OSPrinterKey string `json:"os_printer_key"`
			Published    bool   `json:"published"`
		} `json:"printers"`
	}
	_ = json.Unmarshal(r.Body, &synced)
	if len(synced.Printers) != 1 || synced.Printers[0].Published {
		t.Fatalf("unusable printer was accepted as published: %s", string(r.Body))
	}
	if got := listPrinters(); got != 0 {
		t.Fatalf("unusable printer must be hidden from Mini App, got %d", got)
	}

	// Even a stale database row marked published with an unusable snapshot is
	// filtered from the Mini App list.
	_, restoredHash := h.registerPrinter(dev, true, caps)
	if _, err := h.pool.Exec(ctx, `UPDATE printers SET capabilities='{}'::jsonb, published=TRUE WHERE id=$1`, printerID); err != nil {
		t.Fatalf("corrupt snapshot: %v", err)
	}
	if got := listPrinters(); got != 0 {
		t.Fatalf("stale unusable printer leaked to Mini App, got %d", got)
	}

	// Settings cannot be applied to a printer with unusable capabilities.
	job := h.createJob(100, "Отчёт.pdf", 3)
	good := defaultSettings(caps)
	r = h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 1, "printer_id": printerID, "capabilities_hash": restoredHash, "settings": good,
	}, userHdr)
	h.expectError(r, 409, "PRINTER_UNAVAILABLE")
}
