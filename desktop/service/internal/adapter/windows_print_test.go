//go:build windows

package adapter

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"printsystem/contracts"
)

func TestParseWinBMPTopDown24(t *testing.T) {
	const w, h = 2, 2
	stride := ((w*24 + 31) / 32) * 4
	data := make([]byte, 54+stride*h)
	data[0], data[1] = 'B', 'M'
	binary.LittleEndian.PutUint32(data[10:14], 54)
	binary.LittleEndian.PutUint32(data[14:18], 40)
	binary.LittleEndian.PutUint32(data[18:22], w)
	binary.LittleEndian.PutUint32(data[22:26], 0xFFFFFFFE) // -2, top-down
	binary.LittleEndian.PutUint16(data[26:28], 1)
	binary.LittleEndian.PutUint16(data[28:30], 24)
	// Top row: red, green; bottom row: blue, white.
	copy(data[54:], []byte{0, 0, 255, 0, 255, 0, 0, 0})
	copy(data[54+stride:], []byte{255, 0, 0, 255, 255, 255, 0, 0})
	img, err := parseWinBMP(data)
	if err != nil {
		t.Fatal(err)
	}
	if img.Width != w || img.Height != h {
		t.Fatalf("size = %dx%d, want %dx%d", img.Width, img.Height, w, h)
	}
	want := []byte{
		0, 0, 255, 255, 0, 255, 0, 255,
		255, 0, 0, 255, 255, 255, 255, 255,
	}
	for i := range want {
		if img.Pixels[i] != want[i] {
			t.Fatalf("pixel byte %d = %d, want %d", i, img.Pixels[i], want[i])
		}
	}
}

func TestParseWinBMPBottomUp32(t *testing.T) {
	const w, h = 1, 2
	data := make([]byte, 54+8)
	data[0], data[1] = 'B', 'M'
	binary.LittleEndian.PutUint32(data[10:14], 54)
	binary.LittleEndian.PutUint32(data[14:18], 40)
	binary.LittleEndian.PutUint32(data[18:22], w)
	binary.LittleEndian.PutUint32(data[22:26], h)
	binary.LittleEndian.PutUint16(data[26:28], 1)
	binary.LittleEndian.PutUint16(data[28:30], 32)
	// First stored row is the bottom row (blue), second is the top (red).
	copy(data[54:], []byte{255, 0, 0, 0})
	copy(data[58:], []byte{0, 0, 255, 0})
	img, err := parseWinBMP(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(img.Pixels); got != string([]byte{0, 0, 255, 255, 255, 0, 0, 255}) {
		t.Fatalf("pixels = %v", img.Pixels)
	}
}

func TestParseWinBMPRejectsGarbage(t *testing.T) {
	if _, err := parseWinBMP([]byte("not a bmp")); err == nil {
		t.Fatal("expected error")
	}
}

func TestNUpCellsAndPlacement(t *testing.T) {
	area := printRect{X: 0, Y: 0, W: 100, H: 200}
	cells := nUpCells(2, area, false)
	if len(cells) != 2 || cells[0].H != 100 || cells[1].Y != 100 {
		t.Fatalf("unexpected cells: %+v", cells)
	}
	fit := fitBitmapRect(100, 200, printRect{X: 0, Y: 0, W: 100, H: 100})
	if fit.W != 50 || fit.H != 100 || fit.X != 25 || fit.Y != 0 {
		t.Fatalf("unexpected fit rect: %+v", fit)
	}
	actual := actualPageRect(96, 192, 96, 96, printRect{X: 0, Y: 0, W: 200, H: 300})
	if actual.W != 96 || actual.H != 192 || actual.X != 52 || actual.Y != 54 {
		t.Fatalf("unexpected actual rect: %+v", actual)
	}
}

func TestWindowsJobStatusMapping(t *testing.T) {
	cases := []struct {
		name string
		info jobInfo1W
		want JobState
	}{
		{"deleted", jobInfo1W{Status: jobStatusDeleted}, JobCancelled},
		{"error", jobInfo1W{Status: jobStatusError}, JobFailed},
		{"printed", jobInfo1W{Status: jobStatusPrinted}, JobCompleted},
		{"complete", jobInfo1W{Status: jobStatusComplete}, JobCompleted},
		{"printing", jobInfo1W{Status: jobStatusPrinting}, JobProcessing},
		{"spooling", jobInfo1W{Status: jobStatusSpooling}, JobQueued},
		{"paused", jobInfo1W{Status: jobStatusPaused}, JobProcessing},
		{"idle", jobInfo1W{}, JobQueued},
	}
	for _, tc := range cases {
		if got := windowsJobStatus(tc.info, "").State; got != tc.want {
			t.Errorf("%s: state = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestJobInfo1WLayout(t *testing.T) {
	ptr := unsafe.Sizeof(uintptr(0))
	if got, want := unsafe.Offsetof(jobInfo1W{}.PrinterName), ptr; got != want {
		t.Fatalf("PrinterName offset = %d, want %d", got, want)
	}
	if got, want := unsafe.Offsetof(jobInfo1W{}.Status), 7*ptr; got != want {
		t.Fatalf("Status offset = %d, want %d", got, want)
	}
	if got, want := unsafe.Offsetof(jobInfo1W{}.Priority), 7*ptr+4; got != want {
		t.Fatalf("Priority offset = %d, want %d", got, want)
	}
}

func TestApplyWindowsPrintSettings(t *testing.T) {
	q, tray := "high", "win_bin_2"
	s := contracts.PrintSettings{
		Copies:      3,
		Collate:     true,
		Orientation: "landscape",
		MediaSizeID: "iso_a4_210x297mm",
		Duplex:      "two-sided-long-edge",
		ColorMode:   "color",
		QualityID:   &q,
		InputTrayID: &tray,
	}
	var dm devModeW
	if err := applyWindowsPrintSettings(&dm, s, resolveWindowsOrientation(s.Orientation, 595, 842)); err != nil {
		t.Fatal(err)
	}
	if dm.Fields&dmPaperSize == 0 || dm.PaperSize != 9 {
		t.Fatalf("paper = %d fields=%x", dm.PaperSize, dm.Fields)
	}
	if dm.Orientation != dmOrientLandscape {
		t.Fatalf("orientation = %d", dm.Orientation)
	}
	if dm.Copies != 3 || dm.Collate != 1 {
		t.Fatalf("copies = %d collate=%d", dm.Copies, dm.Collate)
	}
	if dm.Duplex != dmDupVertical || dm.Color != dmColorColor || dm.PrintQuality != -4 || dm.DefaultSource != 2 {
		t.Fatalf("unexpected devmode: %+v", dm)
	}
	if got := resolveWindowsOrientation("auto", 842, 595); got != dmOrientLandscape {
		t.Fatalf("auto landscape = %d", got)
	}
	if got := resolveWindowsOrientation("auto", 595, 842); got != dmOrientPortrait {
		t.Fatalf("auto portrait = %d", got)
	}
}

// TestWindowsLiveRenderPDF is an opt-in diagnostic that renders the first page
// of a PDF through WinRT Windows.Data.Pdf without touching any printer queue.
func TestWindowsLiveRenderPDF(t *testing.T) {
	if os.Getenv("PRINT54_WINDOWS_LIVE_TEST") != "1" {
		t.Skip("set PRINT54_WINDOWS_LIVE_TEST=1 to render a PDF via Windows.Data.Pdf")
	}
	pdf := os.Getenv("PRINT54_LIVE_PDF")
	if pdf == "" {
		pdf = filepath.Join("..", "..", "..", "..", "spikes", "conversion", "out", "doc", "sample.pdf")
	}
	if _, err := os.Stat(pdf); err != nil {
		t.Fatalf("sample PDF not found at %s: %v", pdf, err)
	}
	cleanup, err := enterWinRT()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	doc, err := openWinRTPDF(ctx, pdf)
	if err != nil {
		t.Fatal(err)
	}
	defer doc.close()
	img, err := doc.renderPage(ctx, 0, 150)
	if err != nil {
		t.Fatal(err)
	}
	if img.Width <= 0 || img.Height <= 0 || len(img.Pixels) != img.Width*img.Height*4 {
		t.Fatalf("invalid rendered bitmap: %dx%d len=%d", img.Width, img.Height, len(img.Pixels))
	}
	t.Logf("rendered %d page(s); page 0 = %dx%d pixels, %.0fx%.0f DIP", doc.pageCount, img.Width, img.Height, img.PageWidthDIP, img.PageHeightDIP)
	var white, black, colored int
	for i := 0; i+3 < len(img.Pixels); i += 4 {
		b, g, r := img.Pixels[i], img.Pixels[i+1], img.Pixels[i+2]
		switch {
		case b == 255 && g == 255 && r == 255:
			white++
		case b == 0 && g == 0 && r == 0:
			black++
		default:
			colored++
		}
	}
	t.Logf("pixels: white=%d black=%d other=%d first=%v", white, black, colored, img.Pixels[:8])
	if white == 0 || black+colored == 0 {
		t.Fatalf("rendered page has incorrect pixels: white=%d black=%d other=%d", white, black, colored)
	}
}
