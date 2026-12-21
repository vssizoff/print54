package convert

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/go-pdf/fpdf"
)

// textToPDF renders plain text (no Markdown) to A4 portrait, 10mm margins,
// sans-serif 11pt with automatic line wrapping and pagination.
func (s *Service) textToPDF(text string) ([]byte, error) {
	if len(s.fontTTF) == 0 {
		return nil, fmt.Errorf("%w: шрифт для текстовых документов не встроен", ErrConversionFailed)
	}
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetMargins(10, 10, 10)
	pdf.SetAutoPageBreak(true, 10)
	pdf.AddUTF8FontFromBytes("DejaVu", "", s.fontTTF)
	pdf.AddPage()
	pdf.SetFont("DejaVu", "", 11)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	width := textPageWidthMM - 20
	const lineHeight = 5.6
	for _, line := range lines {
		if line == "" {
			pdf.Ln(lineHeight)
			continue
		}
		pdf.MultiCell(width, lineHeight, line, "", "L", false)
	}
	if pdf.Err() {
		return nil, fmt.Errorf("%w: %v", ErrConversionFailed, pdf.Error())
	}
	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConversionFailed, err)
	}
	return buf.Bytes(), nil
}
