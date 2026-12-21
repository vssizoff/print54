//go:build !windows

package adapter

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"printsystem/contracts"
)

func TestParseLPOptions(t *testing.T) {
	out := `PageSize/Формат бумаги: *A4 A5 Letter
Duplex/Двусторонняя печать: *None DuplexNoTumble DuplexTumble
MediaType/Тип бумаги: *Plain "Glossy Photo"
`
	opts := parseLPOptions(out)
	if len(opts) != 3 {
		t.Fatalf("expected 3 options, got %d: %+v", len(opts), opts)
	}
	if opts[0].Key != "PageSize" || opts[0].Label != "Формат бумаги" || opts[0].Default != "A4" {
		t.Fatalf("unexpected first option: %+v", opts[0])
	}
	if opts[1].Default != "None" || len(opts[1].Values) != 3 {
		t.Fatalf("unexpected duplex option: %+v", opts[1])
	}
	if len(opts[2].Values) != 2 || opts[2].Values[1] != "Glossy Photo" {
		t.Fatalf("quoted value parsing failed: %+v", opts[2])
	}
}

// TestCUPSLocalQueries is a read-only integration check against the local
// CUPS daemon. It never submits or cancels a print job.
func TestCUPSLocalQueries(t *testing.T) {
	a := NewCUPS()
	if _, err := os.Stat(a.SocketPath); err != nil {
		t.Skipf("local CUPS socket not available at %s", a.SocketPath)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	printers, err := a.ListPrinters(ctx)
	if err != nil {
		t.Fatalf("ListPrinters: %v", err)
	}
	if len(printers) == 0 {
		t.Skip("no local CUPS queues installed")
	}
	chosen := printers[0]
	for _, p := range printers {
		if p.SystemName == "DCP-T510W" {
			chosen = p
		}
	}
	if !strings.HasPrefix(chosen.OSPrinterKey, "cups:") || chosen.SystemName == "" {
		t.Fatalf("unexpected printer info: %+v", chosen)
	}
	st, err := a.GetPrinterStatus(ctx, chosen.SystemName)
	if err != nil {
		t.Fatalf("GetPrinterStatus: %v", err)
	}
	if st == "" {
		t.Fatalf("empty printer state")
	}
	caps, err := a.GetCapabilities(ctx, chosen.SystemName)
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if caps.Adapter != "linux-cups" || caps.CapabilityHash == "" {
		t.Fatalf("capabilities not sealed: %+v", caps)
	}
	if len(caps.Standard.MediaSizes) == 0 || len(caps.Standard.ColorModes) == 0 || len(caps.Standard.DuplexModes) == 0 {
		t.Fatalf("missing standard capabilities: %+v", caps.Standard)
	}
	if caps.Standard.MaxCopies < 1 || len(caps.Standard.Orientations) == 0 || len(caps.Standard.Scalings) == 0 {
		t.Fatalf("incomplete standard capabilities: %+v", caps.Standard)
	}
	def := contracts.DefaultSettingsForCapabilities(caps)
	if _, err := contracts.ValidateSettings(caps, def, 2); err != nil {
		t.Fatalf("default settings do not validate against adapter capabilities: %v", err)
	}
	t.Logf("queue=%s state=%s hash=%s media=%d vendor=%d", chosen.SystemName, st, caps.CapabilityHash[:16], len(caps.Standard.MediaSizes), len(caps.VendorOptions))
}
