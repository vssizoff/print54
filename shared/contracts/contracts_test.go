package contracts

import (
	"testing"
	"time"
)

func strp(s string) *string { return &s }

func testCaps() PrinterCapabilities {
	c := PrinterCapabilities{
		Adapter: "test",
		Defaults: CapabilityDefaults{
			MediaSizeID: "iso_a4_210x297mm",
			Duplex:      "two-sided-long-edge",
			ColorMode:   "monochrome",
			QualityID:   strp("normal"),
			VendorOptions: map[string]any{
				"vendor.eco": false,
				"vendor.den": "plain",
			},
		},
		Standard: StandardCapabilities{
			MediaSizes: []MediaSize{
				{ID: "iso_a4_210x297mm", Label: "A4", WidthUM: 210000, HeightUM: 297000},
				{ID: "na_letter_8.5x11in", Label: "Letter"},
			},
			DuplexModes:  []string{"one-sided", "two-sided-long-edge"},
			ColorModes:   []string{"monochrome", "color"},
			Qualities:    []OptionValue{{ID: "normal", Label: "Normal"}, {ID: "high", Label: "High"}},
			InputTrays:   []OptionValue{{ID: "tray1", Label: "Tray 1"}},
			Orientations: []string{"auto", "portrait", "landscape"},
			Scalings:     []string{"actual", "fit"},
			MaxCopies:    99,
			NUpValues:    []int{1, 2, 4},
		},
		VendorOptions: []VendorOptionSchema{
			{ID: "vendor.eco", Label: "Eco", Type: "boolean", Default: false, Available: true, Editable: true},
			{ID: "vendor.den", Label: "Density", Type: "enum", Values: []OptionValue{{ID: "plain", Label: "Plain"}, {ID: "high", Label: "High"}}, Default: "plain", Available: true, Editable: true},
			{ID: "vendor.level", Label: "Level", Type: "integer", Min: f64(0), Max: f64(10), Default: 5, Available: true, Editable: true},
		},
	}
	c.Seal()
	return c
}

func f64(v float64) *float64 { return &v }

func TestCapabilitiesHashStable(t *testing.T) {
	c := testCaps()
	h1 := c.CapabilityHash
	c2 := c
	c2.Standard.MediaSizes = []MediaSize{c.Standard.MediaSizes[1], c.Standard.MediaSizes[0]}
	if got := ComputeCapabilitiesHash(c2); got != h1 {
		t.Fatalf("hash should ignore media order: %s != %s", got, h1)
	}
	c2.Standard.MaxCopies = 50
	if got := ComputeCapabilitiesHash(c2); got == h1 {
		t.Fatal("hash must change when capabilities change")
	}
}

func TestDefaultAndValidateSettings(t *testing.T) {
	c := testCaps()
	s := DefaultSettingsForCapabilities(c)
	if s.Copies != 1 || s.Duplex != "two-sided-long-edge" || s.MediaSizeID != "iso_a4_210x297mm" {
		t.Fatalf("unexpected defaults: %+v", s)
	}
	if s.QualityID == nil || *s.QualityID != "normal" {
		t.Fatalf("quality default: %+v", s.QualityID)
	}
	v, err := ValidateSettings(c, s, 10)
	if err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	if v.VendorOptions["vendor.level"].(int64) != 5 {
		t.Fatalf("vendor default filled: %+v", v.VendorOptions)
	}

	bad := s
	bad.Copies = 100
	if _, err := ValidateSettings(c, bad, 10); err == nil {
		t.Fatal("copies over max must fail")
	}
	bad = s
	bad.Duplex = "two-sided-short-edge"
	if _, err := ValidateSettings(c, bad, 10); err == nil {
		t.Fatal("unsupported duplex must fail")
	}
	bad = s
	bad.VendorOptions = map[string]any{"unknown": true}
	if _, err := ValidateSettings(c, bad, 10); err == nil {
		t.Fatal("unknown vendor option must fail")
	}
	bad = s
	bad.Pages = PagesSpec{Mode: "ranges", Ranges: []PageRange{{From: 1, To: 11}}}
	if _, err := ValidateSettings(c, bad, 10); err == nil {
		t.Fatal("page range outside document must fail")
	}
}

func TestParsePageRanges(t *testing.T) {
	r, err := ParsePageRanges("1-3, 5, 8-10", 12)
	if err != nil {
		t.Fatal(err)
	}
	if FormatPageRanges(r) != "1-3,5,8-10" {
		t.Fatalf("got %s", FormatPageRanges(r))
	}
	if _, err := ParsePageRanges("3-1", 10); err == nil {
		t.Fatal("reverse range must fail")
	}
	if _, err := ParsePageRanges("0", 10); err == nil {
		t.Fatal("zero page must fail")
	}
	if _, err := ParsePageRanges("1-11", 10); err == nil {
		t.Fatal("outside page count must fail")
	}
	r, err = ParsePageRanges("2, 3, 1-2", 5)
	if err != nil || FormatPageRanges(r) != "1-3" {
		t.Fatalf("merge failed: %v %s", err, FormatPageRanges(r))
	}
}

func TestResetUnsupportedOnPrinterSwitch(t *testing.T) {
	c := testCaps()
	c2 := testCaps()
	c2.Standard.DuplexModes = []string{"one-sided"}
	c2.Standard.MediaSizes = []MediaSize{{ID: "na_letter_8.5x11in", Label: "Letter"}}
	c2.Standard.Qualities = nil
	c2.Defaults.MediaSizeID = "na_letter_8.5x11in"
	c2.Defaults.QualityID = nil
	c2.Defaults.Duplex = "one-sided"
	c2.Standard.NUpValues = []int{1}
	c2.VendorOptions = c2.VendorOptions[:1]
	c2.Seal()

	old := DefaultSettingsForCapabilities(c)
	old.Pages = PagesSpec{Mode: "ranges", Ranges: []PageRange{{From: 1, To: 2}}}
	old.NUp = 4
	old.Copies = 2
	old.InputTrayID = strp("tray1")
	old.VendorOptions["vendor.level"] = int64(7)

	got, reset := ResetUnsupportedSettings(old, c2)
	if got.Duplex != "one-sided" || got.MediaSizeID != "na_letter_8.5x11in" || got.QualityID != nil || got.NUp != 1 {
		t.Fatalf("expected resets: %+v", got)
	}
	if got.Copies != 2 || got.Pages.Mode != "ranges" {
		t.Fatalf("compatible fields must survive: %+v", got)
	}
	if _, ok := got.VendorOptions["vendor.level"]; ok {
		t.Fatal("removed vendor option must be dropped")
	}
	if len(reset) == 0 {
		t.Fatal("reset list must be non-empty")
	}
	if _, err := ValidateSettings(c2, got, 10); err != nil {
		t.Fatalf("reset settings must validate: %v", err)
	}
}

func TestStateMachine(t *testing.T) {
	allowed := [][2]JobStatus{
		{JobAwaitingConfiguration, JobQueued},
		{JobQueued, JobReceived},
		{JobReceived, JobPrinting},
		{JobPrinting, JobCompleted},
		{JobPrinting, JobFailed},
		{JobFailed, JobPrinting},
		{JobReceived, JobDeletedOnPC},
		{JobQueued, JobExpired},
	}
	for _, p := range allowed {
		if !CanTransitionJob(p[0], p[1]) {
			t.Errorf("expected allowed %s -> %s", p[0], p[1])
		}
	}
	forbidden := [][2]JobStatus{
		{JobCompleted, JobPrinting},
		{JobExpired, JobQueued},
		{JobAwaitingConfiguration, JobReceived},
		{JobPrinting, JobReceived},
		{JobCancelled, JobQueued},
		{JobDeletedOnPC, JobPrinting},
	}
	for _, p := range forbidden {
		if CanTransitionJob(p[0], p[1]) {
			t.Errorf("expected forbidden %s -> %s", p[0], p[1])
		}
	}
	if !CanTransitionAttempt(AttemptStarting, AttemptSubmitted) || CanTransitionAttempt(AttemptCompleted, AttemptFailed) {
		t.Fatal("attempt transitions wrong")
	}
}

func TestLeaseAndEditPolicy(t *testing.T) {
	now := time.Now()
	job := Job{
		Status:        JobReceived,
		SettingsOwner: OwnerTelegram,
		ExpiresAt:     now.Add(24 * time.Hour),
		PCReceivedAt:  &now,
	}
	lease := now.Add(45 * time.Second)
	if ok, code := CanTelegramEdit(job, now, &lease); !ok {
		t.Fatalf("active lease must allow telegram edit: %s", code)
	}
	expired := now.Add(-time.Second)
	if ok, code := CanTelegramEdit(job, now, &expired); ok || code != "PC_UNAVAILABLE" {
		t.Fatalf("expired lease must freeze telegram edits, got ok=%v code=%s", ok, code)
	}
	job.SettingsOwner = OwnerPC
	if ok, code := CanTelegramEdit(job, now, &lease); ok || code != "CONTROL_ALREADY_TRANSFERRED" {
		t.Fatalf("pc-owned must not be editable: %v %s", ok, code)
	}
	job.SettingsOwner = OwnerTelegram
	if ok, code := CanPCClaimLocally(job, now, &lease); ok || code != "LEASE_ACTIVE" {
		t.Fatalf("offline claim during active lease must fail: %v %s", ok, code)
	}
	if ok, _ := CanPCClaimLocally(job, now, &expired); !ok {
		t.Fatal("offline claim after lease expiry must be allowed")
	}
}

func TestEstimateSheets(t *testing.T) {
	s := DefaultPrintSettings()
	s.Copies = 2
	s.NUp = 2
	s.Duplex = "two-sided-long-edge"
	pages, sheets, reliable := EstimateSheets(10, s)
	if pages != 10 || sheets != 6 || !reliable {
		t.Fatalf("pages=%d sheets=%d reliable=%v", pages, sheets, reliable)
	}
	s.Pages = PagesSpec{Mode: "ranges", Ranges: []PageRange{{From: 1, To: 3}}}
	s.PageParity = "odd"
	s.NUp = 1
	s.Copies = 1
	_, sheets, _ = EstimateSheets(10, s)
	if sheets != 1 { // pages 1 and 3 -> 2 pages, duplex -> 1 sheet
		t.Fatalf("sheets=%d", sheets)
	}
	if got := OrderedPageNumbers(5, PrintSettings{Pages: PagesSpec{Mode: "all"}, PageParity: "even", ReverseOrder: true}); len(got) != 2 || got[0] != 4 || got[1] != 2 {
		t.Fatalf("ordered pages: %v", got)
	}
}
