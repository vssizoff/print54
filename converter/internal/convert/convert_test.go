package convert

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"printsystem/contracts"
)

func loadFont(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../../assets/fonts/DejaVuSans.ttf")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newTestService(t *testing.T) *Service {
	t.Helper()
	return NewService("soffice", 2, 60*time.Second, t.TempDir(), loadFont(t))
}

func TestTextToPDFCyrillic(t *testing.T) {
	svc := newTestService(t)
	text := "Привет, мир!\n\nЭто тестовый документ с кириллицей: Ёё Йй Щщ Ъъ Ыы Ьь Ээ Юю Яя.\n" +
		"Очень длинная строка для проверки автоматического переноса строк и разбиения на несколько страниц. " +
		"Повторяем её много раз. Повторяем её много раз. Повторяем её много раз. Повторяем её много раз. " +
		"Повторяем её много раз. Повторяем её много раз. Повторяем её много раз. Повторяем её много раз.\n"
	for i := 0; i < 25; i++ {
		text += "Строка номер " + string(rune('А'+i%30)) + " для проверки многостраничности.\n"
	}
	res, err := svc.Normalize(context.Background(), Input{Kind: contracts.KindText, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	if res.PageCount < 1 {
		t.Fatalf("pages=%d", res.PageCount)
	}
	if len(res.PDF) < 1000 || res.SHA256 == "" {
		t.Fatalf("unexpected pdf size=%d hash=%s", len(res.PDF), res.SHA256)
	}
	pages, enc, err := svc.InspectPDF(context.Background(), res.PDF)
	if err != nil || enc || pages != res.PageCount {
		t.Fatalf("inspect: pages=%d enc=%v err=%v", pages, enc, err)
	}
}

func TestImagesToPDFOrientationAndOrder(t *testing.T) {
	svc := newTestService(t)
	mk := func(w, h int, c color.RGBA) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.Set(x, y, c)
			}
		}
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		return buf.Bytes()
	}
	// Build a JPEG with EXIF orientation=6 (rotate 90 CW) manually.
	var jbuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for y := 0; y < 20; y++ {
		for x := 0; x < 40; x++ {
			img.Set(x, y, color.RGBA{200, 10, 10, 255})
		}
	}
	_ = jpeg.Encode(&jbuf, img, nil)
	jpg := addExifOrientation(jbuf.Bytes(), 6)
	res, err := svc.Normalize(context.Background(), Input{
		Kind:  contracts.KindPNG,
		Files: [][]byte{mk(30, 60, color.RGBA{10, 100, 200, 255}), mk(60, 30, color.RGBA{10, 200, 100, 255})},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.PageCount != 2 {
		t.Fatalf("images in one job must make 2 pages, got %d", res.PageCount)
	}
	res2, err := svc.Normalize(context.Background(), Input{Kind: contracts.KindJPEG, Files: [][]byte{jpg}})
	if err != nil {
		t.Fatalf("jpeg with exif: %v", err)
	}
	if res2.PageCount != 1 {
		t.Fatalf("pages=%d", res2.PageCount)
	}
	if detectEXIFOrientation(jpg) != 6 {
		t.Fatal("EXIF orientation parser failed")
	}
}

func addExifOrientation(jpg []byte, orientation uint16) []byte {
	// APP1 Exif, big-endian TIFF with a single orientation entry.
	tiff := []byte{
		'M', 'M', 0x00, 0x2A, 0x00, 0x00, 0x00, 0x08,
		0x00, 0x01,
		0x01, 0x12, 0x00, 0x03, 0x00, 0x00, 0x00, 0x01,
		byte(orientation >> 8), byte(orientation), 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segLen := len(payload) + 2
	app1 := []byte{0xFF, 0xE1, byte(segLen >> 8), byte(segLen)}
	app1 = append(app1, payload...)
	out := append([]byte{}, jpg[:2]...)
	out = append(out, app1...)
	out = append(out, jpg[2:]...)
	return out
}

func TestPDFValidationRejectsPasswordAndCorrupt(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	// Valid minimal PDF produced by converter itself.
	good, err := svc.Normalize(ctx, Input{Kind: contracts.KindText, Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	pages, err := ValidatePDF(ctx, good.PDF)
	if err != nil || pages != 1 {
		t.Fatalf("good pdf: %d %v", pages, err)
	}
	if _, err := ValidatePDF(ctx, []byte("%PDF-1.7\nnot valid")); err == nil {
		t.Fatal("corrupt PDF must fail")
	}
	// Use qpdf if available to produce an encrypted PDF.
	if _, err := exec.LookPath("qpdf"); err == nil {
		dir := t.TempDir()
		in := filepath.Join(dir, "in.pdf")
		out := filepath.Join(dir, "enc.pdf")
		_ = os.WriteFile(in, good.PDF, 0o600)
		cmd := exec.Command("qpdf", "--encrypt", "user", "owner", "256", "--", in, out)
		if err := cmd.Run(); err != nil {
			t.Fatalf("qpdf: %v", err)
		}
		enc, _ := os.ReadFile(out)
		_, err := ValidatePDF(ctx, enc)
		if !errors.Is(err, contracts.ErrPasswordProtectedPDF) {
			t.Fatalf("expected password error, got %v", err)
		}
		if _, err := svc.Normalize(ctx, Input{Kind: contracts.KindPDF, Files: [][]byte{enc}}); !errors.Is(err, contracts.ErrPasswordProtectedPDF) {
			t.Fatalf("normalize must reject password pdf: %v", err)
		}
	}
}

func TestOfficeConversionCyrillicAndParallelProfiles(t *testing.T) {
	if _, err := exec.LookPath("soffice"); err != nil {
		t.Skip("LibreOffice not installed")
	}
	svc := newTestService(t)
	ctx := context.Background()
	for _, name := range []string{"sample.docx", "sample.doc", "sample.odt"} {
		data, err := os.ReadFile(filepath.Join("../../testdata", name))
		if err != nil {
			t.Fatalf("missing test data %s: %v", name, err)
		}
		kind, err := contracts.DetectSourceKind(data)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := svc.Normalize(ctx, Input{Kind: kind, Files: [][]byte{data}, Names: []string{name}})
				if err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
				if res.PageCount != 3 {
					t.Errorf("%s: expected 3 pages, got %d", name, res.PageCount)
				}
			}()
		}
		wg.Wait()
	}
	// Corrupted docx must be rejected before LibreOffice.
	if _, err := svc.Normalize(ctx, Input{Kind: contracts.KindDOCX, Files: [][]byte{[]byte("not a real docx")}}); err == nil {
		t.Fatal("corrupt docx must fail")
	}
}
