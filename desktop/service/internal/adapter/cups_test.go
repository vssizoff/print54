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

func TestPPDBorderlessMedia(t *testing.T) {
	opts := parseLPOptions("PageSize/Media Size: *A4 BrA4_B Letter BrLetter_B BrA6_B\n")
	base := []contracts.MediaSize{
		{ID: "iso_a4_210x297mm", Label: "A4", WidthUM: 210000, HeightUM: 297000},
		{ID: "na_letter_8.5x11in", Label: "Letter", WidthUM: 215900, HeightUM: 279400},
	}
	media := appendPPDMedia(base, opts)
	byID := map[string]contracts.MediaSize{}
	for _, m := range media {
		byID[m.ID] = m
	}
	a4b, ok := byID["BrA4_B"]
	if !ok {
		t.Fatalf("BrA4_B was not added: %+v", media)
	}
	if a4b.Label != "A4 (borderless)" || a4b.WidthUM != 210000 || a4b.HeightUM != 297000 {
		t.Fatalf("unexpected BrA4_B media: %+v", a4b)
	}
	if _, ok := byID["BrA6_B"]; !ok {
		t.Fatalf("BrA6_B was not added: %+v", media)
	}
	// Standard IPP media are not duplicated from PPD choices.
	if len(media) != 5 {
		t.Fatalf("expected 5 media entries (2 IPP + 3 PPD extras), got %d: %+v", len(media), media)
	}
	if got := mediaArgsFor("iso_a4_210x297mm", opts); len(got) != 2 || got[1] != "media=iso_a4_210x297mm" {
		t.Fatalf("IPP media must be passed as media=, got %v", got)
	}
	if got := mediaArgsFor("BrA4_B", opts); len(got) != 2 || got[1] != "PageSize=BrA4_B" {
		t.Fatalf("PPD PageSize choice must be passed as PageSize=, got %v", got)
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
	if isPPDPageSize(a.lpoptions(ctx, chosen.SystemName), "BrA4_B") {
		found := false
		for _, m := range caps.Standard.MediaSizes {
			if m.ID == "BrA4_B" && m.Label == "A4 (borderless)" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("queue exposes BrA4_B in PPD but capabilities lack it: %+v", caps.Standard.MediaSizes)
		}
	}
	t.Logf("queue=%s state=%s hash=%s media=%d vendor=%d", chosen.SystemName, st, caps.CapabilityHash[:16], len(caps.Standard.MediaSizes), len(caps.VendorOptions))
}
