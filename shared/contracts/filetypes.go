package contracts

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SourceKind is the detected document kind, independent of file extension.
type SourceKind string

const (
	KindPDF     SourceKind = "pdf"
	KindDOC     SourceKind = "doc"
	KindDOCX    SourceKind = "docx"
	KindODT     SourceKind = "odt"
	KindJPEG    SourceKind = "jpeg"
	KindPNG     SourceKind = "png"
	KindWebP    SourceKind = "webp"
	KindTIFF    SourceKind = "tiff"
	KindText    SourceKind = "text"
	KindUnknown SourceKind = "unknown"
)

var (
	ErrUnsupportedFile      = errors.New("UNSUPPORTED_FILE")
	ErrPasswordProtectedPDF = errors.New("PDF_PASSWORD_PROTECTED")
)

// SourceMIME returns the canonical MIME type for a detected kind.
func (k SourceKind) MIME() string {
	switch k {
	case KindPDF:
		return "application/pdf"
	case KindDOC:
		return "application/msword"
	case KindDOCX:
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case KindODT:
		return "application/vnd.oasis.opendocument.text"
	case KindJPEG:
		return "image/jpeg"
	case KindPNG:
		return "image/png"
	case KindWebP:
		return "image/webp"
	case KindTIFF:
		return "image/tiff"
	case KindText:
		return "text/plain"
	}
	return "application/octet-stream"
}

func (k SourceKind) IsImage() bool {
	switch k {
	case KindJPEG, KindPNG, KindWebP, KindTIFF:
		return true
	}
	return false
}

func (k SourceKind) IsOffice() bool {
	return k == KindDOC || k == KindDOCX || k == KindODT
}

// DetectSourceKind inspects actual bytes and never relies on the extension.
func DetectSourceKind(data []byte) (SourceKind, error) {
	if len(data) == 0 {
		return KindUnknown, fmt.Errorf("%w: пустой файл", ErrUnsupportedFile)
	}
	head := data
	if len(head) > 1024 {
		head = head[:1024]
	}
	if bytes.Contains(head, []byte("%PDF-")) {
		// A PDF header must appear at/near the beginning per ISO 32000.
		return KindPDF, nil
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return KindJPEG, nil
	}
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}) {
		return KindPNG, nil
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return KindWebP, nil
	}
	if len(data) >= 4 && (bytes.Equal(data[:4], []byte{'I', 'I', 0x2A, 0x00}) || bytes.Equal(data[:4], []byte{'M', 'M', 0x00, 0x2A})) {
		return KindTIFF, nil
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{'P', 'K', 0x03, 0x04}) {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return KindUnknown, fmt.Errorf("%w: повреждённый ZIP-контейнер", ErrUnsupportedFile)
		}
		var hasMimetype, hasWord, hasODT bool
		for _, f := range zr.File {
			switch f.Name {
			case "mimetype":
				rc, err := f.Open()
				if err == nil {
					buf := make([]byte, 128)
					n, _ := rc.Read(buf)
					rc.Close()
					if strings.Contains(string(buf[:n]), "application/vnd.oasis.opendocument.text") {
						hasMimetype = true
					}
				}
			case "word/document.xml":
				hasWord = true
			case "content.xml":
				hasODT = true
			}
		}
		if hasMimetype && hasODT {
			return KindODT, nil
		}
		if hasWord {
			return KindDOCX, nil
		}
		return KindUnknown, fmt.Errorf("%w: неподдерживаемый ZIP-документ", ErrUnsupportedFile)
	}
	ole := []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	if len(data) >= 8 && bytes.Equal(data[:8], ole) {
		// Legacy .doc is an OLE2 compound file containing a WordDocument stream
		// stored as UTF-16LE in the directory.
		utf16Name := []byte("W\x00o\x00r\x00d\x00D\x00o\x00c\x00u\x00m\x00e\x00n\x00t\x00")
		if bytes.Contains(data, utf16Name) {
			return KindDOC, nil
		}
		return KindUnknown, fmt.Errorf("%w: OLE-файл не является документом Word", ErrUnsupportedFile)
	}
	// Plain UTF-8 text without NUL/control binary noise.
	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	if !bytes.ContainsRune(sample, 0) && utf8.Valid(data) {
		control := 0
		for _, r := range string(sample) {
			if r < 0x20 && r != '\n' && r != '\r' && r != '\t' && r != '\f' {
				control++
			}
		}
		if control*100 < len(sample) && control <= 2 {
			return KindText, nil
		}
	}
	return KindUnknown, fmt.Errorf("%w: формат файла не распознан", ErrUnsupportedFile)
}

// SanitizeFilename returns a display-safe basename: no path components,
// control characters or path traversal. It never becomes a storage key.
func SanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	// Strip any remaining path separators and control/format characters.
	var b strings.Builder
	runes := 0
	for _, r := range name {
		if r == '/' || r == '\\' || r == ':' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if r == '.' {
			// keep extension dots, collapse leading dots below
			b.WriteRune(r)
			runes++
			continue
		}
		if runes >= 120 {
			break
		}
		b.WriteRune(r)
		runes++
	}
	out := strings.Trim(b.String(), ". ")
	out = strings.TrimLeft(out, ".")
	if out == "" {
		return "document"
	}
	return out
}

// FreshFilename ensures the normalized extension matches detected content.
func FreshFilename(original string, kind SourceKind) string {
	safe := SanitizeFilename(original)
	ext := strings.ToLower(filepath.Ext(safe))
	want := map[SourceKind]string{
		KindPDF: ".pdf", KindDOC: ".doc", KindDOCX: ".docx", KindODT: ".odt",
		KindJPEG: ".jpg", KindPNG: ".png", KindWebP: ".webp", KindTIFF: ".tiff", KindText: ".txt",
	}[kind]
	if want == "" {
		return safe
	}
	base := strings.TrimSuffix(safe, filepath.Ext(safe))
	if base == "" {
		base = "document"
	}
	if ext == want || (kind == KindJPEG && ext == ".jpeg") || (kind == KindTIFF && ext == ".tif") {
		return safe
	}
	return base + want
}
