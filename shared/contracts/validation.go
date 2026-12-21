package contracts

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// ParsePageRanges parses strings like "1-3, 5, 8-10" into normalized,
// sorted, non-overlapping inclusive ranges clamped/validated against pageCount.
func ParsePageRanges(spec string, pageCount int) ([]PageRange, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, fmt.Errorf("пустой список страниц")
	}
	var ranges []PageRange
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("пустой диапазон страниц")
		}
		var from, to int
		if idx := strings.Index(part, "-"); idx >= 0 {
			a := strings.TrimSpace(part[:idx])
			b := strings.TrimSpace(part[idx+1:])
			if a == "" || b == "" || strings.Contains(b, "-") {
				return nil, fmt.Errorf("некорректный диапазон %q", part)
			}
			var err error
			from, err = strconv.Atoi(a)
			if err != nil {
				return nil, fmt.Errorf("некорректный диапазон %q", part)
			}
			to, err = strconv.Atoi(b)
			if err != nil {
				return nil, fmt.Errorf("некорректный диапазон %q", part)
			}
			if from > to {
				return nil, fmt.Errorf("диапазон %q задан в обратном порядке", part)
			}
		} else {
			n, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("некорректная страница %q", part)
			}
			from, to = n, n
		}
		if from < 1 || (pageCount > 0 && to > pageCount) {
			return nil, fmt.Errorf("страницы вне диапазона документа (1-%d)", pageCount)
		}
		ranges = append(ranges, PageRange{From: from, To: to})
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].From == ranges[j].From {
			return ranges[i].To < ranges[j].To
		}
		return ranges[i].From < ranges[j].From
	})
	merged := ranges[:0]
	for _, r := range ranges {
		if len(merged) > 0 && r.From <= merged[len(merged)-1].To+1 {
			if r.To > merged[len(merged)-1].To {
				merged[len(merged)-1].To = r.To
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged, nil
}

// FormatPageRanges renders normalized ranges for display/driver options.
func FormatPageRanges(ranges []PageRange) string {
	parts := make([]string, 0, len(ranges))
	for _, r := range ranges {
		if r.From == r.To {
			parts = append(parts, strconv.Itoa(r.From))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", r.From, r.To))
		}
	}
	return strings.Join(parts, ",")
}

// ValidateSettings validates settings strictly against the capability
// snapshot and the number of pages in the normalized PDF (if known).
func ValidateSettings(caps PrinterCapabilities, s PrintSettings, pageCount int) (PrintSettings, error) {
	verr := &ValidationError{}
	out := s
	if out.VendorOptions == nil {
		out.VendorOptions = map[string]any{}
	}

	// copies
	maxCopies := caps.Standard.MaxCopies
	if maxCopies <= 0 {
		maxCopies = 999
	}
	if out.Copies < 1 || out.Copies > maxCopies {
		verr.Add("copies", "out_of_range", fmt.Sprintf("число копий должно быть от 1 до %d", maxCopies))
	}

	// pages
	switch out.Pages.Mode {
	case "", "all":
		out.Pages = PagesSpec{Mode: "all", Ranges: []PageRange{}}
	case "ranges":
		if len(out.Pages.Ranges) == 0 {
			verr.Add("pages", "empty", "укажите диапазоны страниц")
			break
		}
		var norm []PageRange
		for i, r := range out.Pages.Ranges {
			if r.From < 1 || r.To < r.From || (pageCount > 0 && r.To > pageCount) {
				verr.Add("pages", "out_of_range", fmt.Sprintf("диапазон %d вне документа", i+1))
				continue
			}
			norm = append(norm, r)
		}
		if len(norm) > 0 {
			sort.Slice(norm, func(i, j int) bool { return norm[i].From < norm[j].From })
			merged := norm[:0]
			for _, r := range norm {
				if len(merged) > 0 && r.From <= merged[len(merged)-1].To+1 {
					if r.To > merged[len(merged)-1].To {
						merged[len(merged)-1].To = r.To
					}
					continue
				}
				merged = append(merged, r)
			}
			out.Pages.Ranges = merged
		}
	default:
		verr.Add("pages", "invalid", "неизвестный режим выбора страниц")
	}

	// orientation
	if out.Orientation == "" {
		out.Orientation = "auto"
	}
	if len(caps.Standard.Orientations) == 0 {
		if out.Orientation != "auto" {
			verr.Add("orientation", "unsupported", "ориентация не поддерживается драйвером")
		}
	} else if !contains(caps.Standard.Orientations, out.Orientation) {
		verr.Add("orientation", "unsupported", "ориентация не поддерживается драйвером")
	}

	// duplex
	if !contains(caps.Standard.DuplexModes, out.Duplex) {
		verr.Add("duplex", "unsupported", "режим duplex не поддерживается драйвером")
	}

	// color
	if len(caps.Standard.ColorModes) == 0 {
		if out.ColorMode != "" {
			verr.Add("color_mode", "unsupported", "цветной режим не поддерживается драйвером")
		}
	} else if !contains(caps.Standard.ColorModes, out.ColorMode) {
		verr.Add("color_mode", "unsupported", "цветной режим не поддерживается драйвером")
	}

	// media
	if len(caps.Standard.MediaSizes) == 0 {
		verr.Add("media_size_id", "unsupported", "драйвер не сообщает размеры бумаги")
	} else if !hasMedia(caps.Standard.MediaSizes, out.MediaSizeID) {
		verr.Add("media_size_id", "unsupported", "размер бумаги не поддерживается драйвером")
	}

	// scaling
	if out.Scaling == "" {
		out.Scaling = "actual"
	}
	if len(caps.Standard.Scalings) == 0 {
		if out.Scaling != "actual" {
			verr.Add("scaling", "unsupported", "масштабирование не поддерживается драйвером")
		}
	} else if !contains(caps.Standard.Scalings, out.Scaling) {
		verr.Add("scaling", "unsupported", "масштабирование не поддерживается драйвером")
	}

	// quality
	if len(caps.Standard.Qualities) == 0 {
		if out.QualityID != nil && *out.QualityID != "" {
			verr.Add("quality_id", "unsupported", "качество печати не поддерживается драйвером")
		}
		out.QualityID = nil
	} else if out.QualityID == nil || !hasOption(caps.Standard.Qualities, *out.QualityID) {
		verr.Add("quality_id", "unsupported", "качество печати не поддерживается драйвером")
	}

	// input tray
	if out.InputTrayID != nil && *out.InputTrayID == "" {
		out.InputTrayID = nil
	}
	if out.InputTrayID != nil {
		if len(caps.Standard.InputTrays) == 0 || !hasOption(caps.Standard.InputTrays, *out.InputTrayID) {
			verr.Add("input_tray_id", "unsupported", "лоток подачи не поддерживается драйвером")
		}
	}

	// n-up
	if out.NUp == 0 {
		out.NUp = 1
	}
	if out.NUp != 1 && !containsInt(caps.Standard.NUpValues, out.NUp) {
		verr.Add("n_up", "unsupported", "N-up значение не поддерживается драйвером")
	}

	// parity
	switch out.PageParity {
	case "", "all":
		out.PageParity = "all"
	case "odd", "even":
	default:
		verr.Add("page_parity", "invalid", "неизвестный режим чётности страниц")
	}

	// vendor options
	schemas := map[string]VendorOptionSchema{}
	for _, v := range caps.VendorOptions {
		schemas[v.ID] = v
	}
	for k, v := range out.VendorOptions {
		sc, ok := schemas[k]
		if !ok {
			verr.Add("vendor_options."+k, "unknown", "неизвестная опция драйвера")
			continue
		}
		if !sc.Available || !sc.Editable {
			verr.Add("vendor_options."+k, "readonly", "опция недоступна для изменения")
			continue
		}
		if msg := validateVendorValue(sc, v); msg != "" {
			verr.Add("vendor_options."+k, "invalid", msg)
			continue
		}
		out.VendorOptions[k] = normalizeVendorValue(sc, v)
	}
	// fill defaults for available options not provided
	for _, sc := range caps.VendorOptions {
		if !sc.Available {
			continue
		}
		if _, ok := out.VendorOptions[sc.ID]; !ok {
			out.VendorOptions[sc.ID] = normalizeVendorValue(sc, sc.Default)
		}
	}

	if len(verr.Errors) > 0 {
		return out, verr
	}
	return out, nil
}

func validateVendorValue(sc VendorOptionSchema, v any) string {
	switch sc.Type {
	case "boolean":
		if _, ok := ToBool(v); !ok {
			return "ожидается логическое значение"
		}
	case "enum":
		s, ok := v.(string)
		if !ok {
			return "ожидается одно из допустимых значений"
		}
		if !hasOption(sc.Values, s) {
			return "значение отсутствует в списке драйвера"
		}
	case "integer":
		f, ok := ToFloat(v)
		if !ok || math.Trunc(f) != f {
			return "ожидается целое число"
		}
		if sc.Min != nil && f < *sc.Min {
			return fmt.Sprintf("значение меньше %v", *sc.Min)
		}
		if sc.Max != nil && f > *sc.Max {
			return fmt.Sprintf("значение больше %v", *sc.Max)
		}
	case "number":
		f, ok := ToFloat(v)
		if !ok {
			return "ожидается число"
		}
		if sc.Min != nil && f < *sc.Min {
			return fmt.Sprintf("значение меньше %v", *sc.Min)
		}
		if sc.Max != nil && f > *sc.Max {
			return fmt.Sprintf("значение больше %v", *sc.Max)
		}
	case "string":
		s, ok := v.(string)
		if !ok {
			return "ожидается строка"
		}
		if len(s) > 1024 {
			return "слишком длинное значение"
		}
	default:
		return "неизвестный тип опции"
	}
	return ""
}

func normalizeVendorValue(sc VendorOptionSchema, v any) any {
	switch sc.Type {
	case "boolean":
		if b, ok := ToBool(v); ok {
			return b
		}
		if b, ok := ToBool(sc.Default); ok {
			return b
		}
		return false
	case "integer":
		f, _ := ToFloat(v)
		return int64(math.Round(f))
	case "number":
		f, _ := ToFloat(v)
		return f
	case "string", "enum":
		if s, ok := v.(string); ok {
			return s
		}
		if s, ok := sc.Default.(string); ok {
			return s
		}
		return ""
	default:
		return v
	}
}

// ToBool converts JSON/Go boolean-like values.
func ToBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(x) {
		case "true", "on", "1", "yes":
			return true, true
		case "false", "off", "0", "no":
			return false, true
		}
	case float64:
		return x != 0, true
	case int:
		return x != 0, true
	case int64:
		return x != 0, true
	}
	return false, false
}

// ToFloat converts JSON/Go numeric values.
func ToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint64:
		return float64(x), true
	case jsonNumber:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(x, 64)
		if err == nil {
			return f, true
		}
	}
	return 0, false
}

// jsonNumber is satisfied by encoding/json.Number without importing encoding/json here.
type jsonNumber interface{ Float64() (float64, error) }

// ResetUnsupportedSettings implements printer switching: every setting that is
// not valid for the new capabilities is reset to the new driver's default.
// The returned field list names what was reset so the UI can inform the operator.
func ResetUnsupportedSettings(old PrintSettings, caps PrinterCapabilities) (PrintSettings, []string) {
	def := DefaultSettingsForCapabilities(caps)
	out := old
	out.VendorOptions = map[string]any{}
	var reset []string

	if out.Copies < 1 || (caps.Standard.MaxCopies > 0 && out.Copies > caps.Standard.MaxCopies) {
		out.Copies = def.Copies
		reset = append(reset, "copies")
	}
	if out.Pages.Mode == "" {
		out.Pages = PagesSpec{Mode: "all", Ranges: []PageRange{}}
	}
	if !validStringOption(out.Orientation, caps.Standard.Orientations) {
		out.Orientation = def.Orientation
		reset = append(reset, "orientation")
	}
	if !validStringOption(out.Duplex, caps.Standard.DuplexModes) {
		out.Duplex = def.Duplex
		reset = append(reset, "duplex")
	}
	if !validStringOption(out.ColorMode, caps.Standard.ColorModes) {
		out.ColorMode = def.ColorMode
		reset = append(reset, "color_mode")
	}
	if !hasMedia(caps.Standard.MediaSizes, out.MediaSizeID) {
		out.MediaSizeID = def.MediaSizeID
		reset = append(reset, "media_size_id")
	}
	if !validStringOptionDefault(out.Scaling, caps.Standard.Scalings, "actual") {
		out.Scaling = def.Scaling
		reset = append(reset, "scaling")
	}
	if len(caps.Standard.Qualities) == 0 {
		if out.QualityID != nil {
			reset = append(reset, "quality_id")
		}
		out.QualityID = def.QualityID
	} else if out.QualityID == nil || !hasOption(caps.Standard.Qualities, *out.QualityID) {
		out.QualityID = def.QualityID
		reset = append(reset, "quality_id")
	}
	if out.InputTrayID != nil && (len(caps.Standard.InputTrays) == 0 || !hasOption(caps.Standard.InputTrays, *out.InputTrayID)) {
		out.InputTrayID = def.InputTrayID
		reset = append(reset, "input_tray_id")
	}
	if out.NUp == 0 {
		out.NUp = 1
	}
	if out.NUp != 1 && !containsInt(caps.Standard.NUpValues, out.NUp) {
		out.NUp = def.NUp
		reset = append(reset, "n_up")
	}
	if out.PageParity != "all" && out.PageParity != "odd" && out.PageParity != "even" {
		out.PageParity = "all"
		reset = append(reset, "page_parity")
	}
	schemas := map[string]VendorOptionSchema{}
	for _, v := range caps.VendorOptions {
		schemas[v.ID] = v
	}
	for k, v := range old.VendorOptions {
		sc, ok := schemas[k]
		if !ok || !sc.Available || !sc.Editable || validateVendorValue(sc, v) != "" {
			reset = append(reset, "vendor_options."+k)
			continue
		}
		out.VendorOptions[k] = normalizeVendorValue(sc, v)
	}
	for _, sc := range caps.VendorOptions {
		if !sc.Available {
			continue
		}
		if _, ok := out.VendorOptions[sc.ID]; !ok {
			out.VendorOptions[sc.ID] = normalizeVendorValue(sc, sc.Default)
		}
	}
	if len(reset) == 0 {
		return out, nil
	}
	return out, reset
}

func validStringOption(v string, allowed []string) bool {
	if len(allowed) == 0 {
		return v == ""
	}
	return contains(allowed, v)
}

func validStringOptionDefault(v string, allowed []string, def string) bool {
	if v == "" {
		v = def
	}
	if len(allowed) == 0 {
		return v == def
	}
	return contains(allowed, v)
}

// SelectedPageCount returns the number of PDF pages selected by page ranges
// and odd/even parity.
func SelectedPageCount(pageCount int, s PrintSettings) int {
	if pageCount <= 0 {
		return 0
	}
	selected := make([]bool, pageCount+1)
	if s.Pages.Mode == "ranges" && len(s.Pages.Ranges) > 0 {
		for _, r := range s.Pages.Ranges {
			from, to := r.From, r.To
			if from < 1 {
				from = 1
			}
			if to > pageCount {
				to = pageCount
			}
			for p := from; p <= to; p++ {
				selected[p] = true
			}
		}
	} else {
		for p := 1; p <= pageCount; p++ {
			selected[p] = true
		}
	}
	count := 0
	for p := 1; p <= pageCount; p++ {
		if !selected[p] {
			continue
		}
		switch s.PageParity {
		case "odd":
			if p%2 == 0 {
				continue
			}
		case "even":
			if p%2 == 1 {
				continue
			}
		}
		count++
	}
	return count
}

// EstimateSheets returns (selected document pages, estimated physical sheets,
// reliability). Sheets accounts for duplex and N-up. Estimation is marked
// unreliable when N-up is unsupported/unknown or copies are collated with
// complex parity — UI must separately show document page count.
func EstimateSheets(pageCount int, s PrintSettings) (int, int, bool) {
	pages := SelectedPageCount(pageCount, s)
	if pages == 0 {
		return 0, 0, false
	}
	duplexFactor := 1
	reliable := true
	switch s.Duplex {
	case "two-sided-long-edge", "two-sided-short-edge":
		duplexFactor = 2
	case "one-sided", "":
	default:
		reliable = false
	}
	nup := s.NUp
	if nup < 1 {
		nup = 1
	}
	if nup != 1 && nup != 2 && nup != 4 && nup != 6 && nup != 9 {
		reliable = false
	}
	sheetsPerCopy := int(math.Ceil(float64(pages) / float64(nup*duplexFactor)))
	copies := s.Copies
	if copies < 1 {
		copies = 1
	}
	return pages, sheetsPerCopy * copies, reliable
}

// OrderedPageNumbers returns the actual PDF page order selected by settings
// (ranges, parity, reverse), used by PDF preparation before submission.
func OrderedPageNumbers(pageCount int, s PrintSettings) []int {
	if pageCount <= 0 {
		return nil
	}
	selected := make([]bool, pageCount+1)
	if s.Pages.Mode == "ranges" && len(s.Pages.Ranges) > 0 {
		for _, r := range s.Pages.Ranges {
			for p := r.From; p <= r.To; p++ {
				if p >= 1 && p <= pageCount {
					selected[p] = true
				}
			}
		}
	} else {
		for p := 1; p <= pageCount; p++ {
			selected[p] = true
		}
	}
	var out []int
	for p := 1; p <= pageCount; p++ {
		if !selected[p] {
			continue
		}
		if s.PageParity == "odd" && p%2 == 0 {
			continue
		}
		if s.PageParity == "even" && p%2 == 1 {
			continue
		}
		out = append(out, p)
	}
	if s.ReverseOrder {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out
}
