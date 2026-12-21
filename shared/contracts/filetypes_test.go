package contracts

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"testing"
)

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd":        "passwd",
		`C:\Windows\evil.docx`:    "evil.docx",
		"..\\..\\x\x00y.pdf":      "xy.pdf",
		"   ...   ":               "document",
		"Отчёт за март 2026.docx": "Отчёт за март 2026.docx",
	}
	for in, want := range cases {
		if got := SanitizeFilename(in); got != want {
			t.Errorf("SanitizeFilename(%q)=%q want %q", in, got, want)
		}
	}
	fresh := FreshFilename("photo.exe", KindPNG)
	if fresh != "photo.png" {
		t.Fatalf("fresh filename: %s", fresh)
	}
}

func TestDetectSourceKind(t *testing.T) {
	kind, err := DetectSourceKind([]byte("%PDF-1.7\n..."))
	if err != nil || kind != KindPDF {
		t.Fatalf("pdf detection: %v %v", kind, err)
	}
	kind, err = DetectSourceKind([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0})
	if err != nil || kind != KindJPEG {
		t.Fatalf("jpeg detection: %v %v", kind, err)
	}
	kind, err = DetectSourceKind([]byte("Привет, это обычный текст.\nВторая строка"))
	if err != nil || kind != KindText {
		t.Fatalf("text detection: %v %v", kind, err)
	}
	if _, err := DetectSourceKind([]byte{0x00, 0x01, 0x02, 0xFF, 0xFE, 0x00}); !errors.Is(err, ErrUnsupportedFile) {
		t.Fatalf("binary garbage must be unsupported, got %v", err)
	}
	// ZIP that is not docx/odt
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("foo.txt")
	_, _ = w.Write([]byte("hello"))
	zw.Close()
	if _, err := DetectSourceKind(buf.Bytes()); !errors.Is(err, ErrUnsupportedFile) {
		t.Fatalf("arbitrary zip must be unsupported, got %v", err)
	}
	// sample files produced by the conversion spike
	if data, err := os.ReadFile("../../../spikes/conversion/samples/sample.docx"); err == nil {
		kind, err := DetectSourceKind(data)
		if err != nil || kind != KindDOCX {
			t.Fatalf("sample docx detection: %v %v", kind, err)
		}
	}
	if data, err := os.ReadFile("../../../spikes/conversion/samples/sample.odt"); err == nil {
		kind, err := DetectSourceKind(data)
		if err != nil || kind != KindODT {
			t.Fatalf("sample odt detection: %v %v", kind, err)
		}
	}
	if data, err := os.ReadFile("../../../spikes/conversion/samples/sample.doc"); err == nil {
		kind, err := DetectSourceKind(data)
		if err != nil || kind != KindDOC {
			t.Fatalf("sample doc detection: %v %v", kind, err)
		}
	}
}
