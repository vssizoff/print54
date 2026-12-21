// Package contracts contains the shared data model used by the server,
// converter, PC print service and (via JSON) the Mini App and desktop UI.
package contracts

import "fmt"

const (
	SettingsSchemaVersion     = 1
	CapabilitiesSchemaVersion = 1
	MaxSourceFileBytes        = 20_000_000
)

// PageRange is an inclusive 1-based page range.
type PageRange struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// PagesSpec selects either all pages or explicit ranges.
type PagesSpec struct {
	Mode   string      `json:"mode"` // all | ranges
	Ranges []PageRange `json:"ranges"`
}

// PrintSettings is the single normalized settings model shared by all clients
// and the backend. Driver-specific values are validated against
// PrinterCapabilities before they are ever sent to an OS spooler.
type PrintSettings struct {
	Copies        int            `json:"copies"`
	Pages         PagesSpec      `json:"pages"`
	Orientation   string         `json:"orientation"` // auto | portrait | landscape
	Duplex        string         `json:"duplex"`      // one-sided | two-sided-long-edge | two-sided-short-edge
	ColorMode     string         `json:"color_mode"`  // monochrome | color
	MediaSizeID   string         `json:"media_size_id"`
	Scaling       string         `json:"scaling"` // actual | fit
	QualityID     *string        `json:"quality_id"`
	InputTrayID   *string        `json:"input_tray_id"`
	NUp           int            `json:"n_up"`
	PageParity    string         `json:"page_parity"` // all | odd | even
	ReverseOrder  bool           `json:"reverse_order"`
	Collate       bool           `json:"collate"`
	VendorOptions map[string]any `json:"vendor_options"`
}

// DefaultPrintSettings returns a safe structural default independent of a
// specific printer. Prefer DefaultSettingsForCapabilities whenever the
// capability snapshot is known.
func DefaultPrintSettings() PrintSettings {
	return PrintSettings{
		Copies:        1,
		Pages:         PagesSpec{Mode: "all", Ranges: []PageRange{}},
		Orientation:   "auto",
		Duplex:        "one-sided",
		ColorMode:     "monochrome",
		MediaSizeID:   "iso_a4_210x297mm",
		Scaling:       "actual",
		QualityID:     nil,
		InputTrayID:   nil,
		NUp:           1,
		PageParity:    "all",
		ReverseOrder:  false,
		Collate:       true,
		VendorOptions: map[string]any{},
	}
}

// FieldError describes a single validation failure.
type FieldError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidationError aggregates field errors.
type ValidationError struct {
	Errors []FieldError `json:"errors"`
}

func (e *ValidationError) Error() string {
	if len(e.Errors) == 0 {
		return "validation error"
	}
	return fmt.Sprintf("validation error: %s: %s", e.Errors[0].Field, e.Errors[0].Message)
}

func (e *ValidationError) Add(field, code, msg string) {
	e.Errors = append(e.Errors, FieldError{Field: field, Code: code, Message: msg})
}
