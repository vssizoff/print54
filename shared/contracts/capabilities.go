package contracts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
)

// MediaSize is a paper/media size exposed by the driver.
type MediaSize struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	WidthUM  int    `json:"width_um,omitempty"`
	HeightUM int    `json:"height_um,omitempty"`
}

// OptionValue is a labelled driver value (quality, tray, enum vendor option).
type OptionValue struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// VendorOptionSchema is a dynamic driver-specific field. Only options the
// adapter can actually read and safely apply are published.
type VendorOptionSchema struct {
	ID        string        `json:"id"`
	Label     string        `json:"label"`
	Type      string        `json:"type"` // boolean | enum | integer | number | string
	Values    []OptionValue `json:"values,omitempty"`
	Min       *float64      `json:"min,omitempty"`
	Max       *float64      `json:"max,omitempty"`
	Default   any           `json:"default"`
	Advanced  bool          `json:"advanced"`
	Available bool          `json:"available"`
	Editable  bool          `json:"editable"`
	Group     string        `json:"group,omitempty"`
}

// StandardCapabilities holds normalized standard print options.
type StandardCapabilities struct {
	MediaSizes   []MediaSize   `json:"media_sizes"`
	DuplexModes  []string      `json:"duplex_modes"`
	ColorModes   []string      `json:"color_modes"`
	Qualities    []OptionValue `json:"qualities"`
	InputTrays   []OptionValue `json:"input_trays"`
	Orientations []string      `json:"orientations,omitempty"`
	Scalings     []string      `json:"scalings,omitempty"`
	MaxCopies    int           `json:"max_copies"`
	NUpValues    []int         `json:"n_up_values"`
}

// CapabilityDefaults are driver defaults; missing values fall back to the
// first supported value.
type CapabilityDefaults struct {
	Copies        int            `json:"copies,omitempty"`
	Orientation   string         `json:"orientation,omitempty"`
	Duplex        string         `json:"duplex,omitempty"`
	ColorMode     string         `json:"color_mode,omitempty"`
	MediaSizeID   string         `json:"media_size_id,omitempty"`
	Scaling       string         `json:"scaling,omitempty"`
	QualityID     *string        `json:"quality_id,omitempty"`
	InputTrayID   *string        `json:"input_tray_id,omitempty"`
	NUp           int            `json:"n_up,omitempty"`
	Collate       *bool          `json:"collate,omitempty"`
	VendorOptions map[string]any `json:"vendor_options,omitempty"`
}

// PrinterCapabilities is an immutable snapshot of what a printer queue
// actually exposes through the OS/driver.
type PrinterCapabilities struct {
	SchemaVersion  int                  `json:"schema_version"`
	Adapter        string               `json:"adapter"`
	CapabilityHash string               `json:"capability_hash"`
	Defaults       CapabilityDefaults   `json:"defaults"`
	Standard       StandardCapabilities `json:"standard"`
	VendorOptions  []VendorOptionSchema `json:"vendor_options"`
}

// ComputeCapabilitiesHash canonicalizes the snapshot and returns sha256:<hex>.
// The hash is computed over schema, adapter, defaults, standard and vendor
// schemas (excluding the hash field itself).
func ComputeCapabilitiesHash(caps PrinterCapabilities) string {
	c := caps
	c.CapabilityHash = ""
	// Canonicalize unordered collections for a stable hash.
	media := append([]MediaSize(nil), c.Standard.MediaSizes...)
	sort.Slice(media, func(i, j int) bool { return media[i].ID < media[j].ID })
	c.Standard.MediaSizes = media
	qual := append([]OptionValue(nil), c.Standard.Qualities...)
	sort.Slice(qual, func(i, j int) bool { return qual[i].ID < qual[j].ID })
	c.Standard.Qualities = qual
	trays := append([]OptionValue(nil), c.Standard.InputTrays...)
	sort.Slice(trays, func(i, j int) bool { return trays[i].ID < trays[j].ID })
	c.Standard.InputTrays = trays
	vendor := append([]VendorOptionSchema(nil), c.VendorOptions...)
	sort.Slice(vendor, func(i, j int) bool { return vendor[i].ID < vendor[j].ID })
	for i := range vendor {
		vals := append([]OptionValue(nil), vendor[i].Values...)
		sort.Slice(vals, func(a, b int) bool { return vals[a].ID < vals[b].ID })
		vendor[i].Values = vals
	}
	c.VendorOptions = vendor
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Seal computes and stores CapabilityHash.
func (c *PrinterCapabilities) Seal() string {
	c.SchemaVersion = CapabilitiesSchemaVersion
	c.CapabilityHash = ComputeCapabilitiesHash(*c)
	return c.CapabilityHash
}

// Usable reports whether the snapshot contains the minimum data required to
// configure and validate print settings. A failed driver capability read is
// stored as a zero snapshot and must never be published to the Mini App or
// treated as a printable queue.
func (c PrinterCapabilities) Usable() bool {
	return c.SchemaVersion == CapabilitiesSchemaVersion &&
		strings.TrimSpace(c.Adapter) != "" &&
		len(c.Standard.MediaSizes) > 0 &&
		len(c.Standard.DuplexModes) > 0 &&
		len(c.Standard.ColorModes) > 0
}

// DefaultSettingsForCapabilities builds a settings value where every field is
// chosen from the driver defaults or the first supported value.
func DefaultSettingsForCapabilities(caps PrinterCapabilities) PrintSettings {
	s := DefaultPrintSettings()
	s.VendorOptions = map[string]any{}
	d := caps.Defaults
	// copies
	if d.Copies > 0 && (caps.Standard.MaxCopies == 0 || d.Copies <= caps.Standard.MaxCopies) {
		s.Copies = d.Copies
	} else {
		s.Copies = 1
	}
	// orientation
	if contains(caps.Standard.Orientations, d.Orientation) && d.Orientation != "" {
		s.Orientation = d.Orientation
	} else if contains(caps.Standard.Orientations, "auto") {
		s.Orientation = "auto"
	} else if len(caps.Standard.Orientations) > 0 {
		s.Orientation = caps.Standard.Orientations[0]
	} else {
		s.Orientation = "auto"
	}
	// duplex
	if contains(caps.Standard.DuplexModes, d.Duplex) && d.Duplex != "" {
		s.Duplex = d.Duplex
	} else if contains(caps.Standard.DuplexModes, "one-sided") {
		s.Duplex = "one-sided"
	} else if len(caps.Standard.DuplexModes) > 0 {
		s.Duplex = caps.Standard.DuplexModes[0]
	} else {
		s.Duplex = "one-sided"
	}
	// color
	if contains(caps.Standard.ColorModes, d.ColorMode) && d.ColorMode != "" {
		s.ColorMode = d.ColorMode
	} else if contains(caps.Standard.ColorModes, "monochrome") {
		s.ColorMode = "monochrome"
	} else if len(caps.Standard.ColorModes) > 0 {
		s.ColorMode = caps.Standard.ColorModes[0]
	} else {
		s.ColorMode = "monochrome"
	}
	// media
	if hasMedia(caps.Standard.MediaSizes, d.MediaSizeID) && d.MediaSizeID != "" {
		s.MediaSizeID = d.MediaSizeID
	} else if len(caps.Standard.MediaSizes) > 0 {
		s.MediaSizeID = caps.Standard.MediaSizes[0].ID
	}
	if d.Scaling != "" && (len(caps.Standard.Scalings) == 0 || contains(caps.Standard.Scalings, d.Scaling)) {
		s.Scaling = d.Scaling
	} else if len(caps.Standard.Scalings) > 0 && !contains(caps.Standard.Scalings, s.Scaling) {
		s.Scaling = caps.Standard.Scalings[0]
	}
	if d.QualityID != nil && hasOption(caps.Standard.Qualities, *d.QualityID) {
		v := *d.QualityID
		s.QualityID = &v
	} else if len(caps.Standard.Qualities) > 0 {
		v := caps.Standard.Qualities[0].ID
		s.QualityID = &v
	} else {
		s.QualityID = nil
	}
	if d.InputTrayID != nil && hasOption(caps.Standard.InputTrays, *d.InputTrayID) {
		v := *d.InputTrayID
		s.InputTrayID = &v
	} else if len(caps.Standard.InputTrays) > 0 {
		v := caps.Standard.InputTrays[0].ID
		s.InputTrayID = &v
	} else {
		s.InputTrayID = nil
	}
	if d.NUp >= 1 && containsInt(caps.Standard.NUpValues, d.NUp) {
		s.NUp = d.NUp
	} else if containsInt(caps.Standard.NUpValues, 1) || len(caps.Standard.NUpValues) == 0 {
		s.NUp = 1
	} else {
		s.NUp = caps.Standard.NUpValues[0]
	}
	if d.Collate != nil {
		s.Collate = *d.Collate
	} else {
		s.Collate = true
	}
	for _, v := range caps.VendorOptions {
		if !v.Available {
			continue
		}
		if d.VendorOptions != nil {
			if val, ok := d.VendorOptions[v.ID]; ok && validateVendorValue(v, val) == "" {
				s.VendorOptions[v.ID] = normalizeVendorValue(v, val)
				continue
			}
		}
		s.VendorOptions[v.ID] = normalizeVendorValue(v, v.Default)
	}
	return s
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func hasMedia(list []MediaSize, id string) bool {
	for _, m := range list {
		if m.ID == id {
			return true
		}
	}
	return false
}

func hasOption(list []OptionValue, id string) bool {
	for _, o := range list {
		if o.ID == id {
			return true
		}
	}
	return false
}
