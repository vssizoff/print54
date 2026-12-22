//go:build !windows

package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OpenPrinting/goipp"

	"printsystem/contracts"
)

// CUPSAdapter talks to the local CUPS daemon through its Unix domain socket
// using IPP (Get-Printer-Attributes, Get-Job-Attributes, Cancel-Job) and uses
// CUPS CLI helpers (lpstat/lpoptions/lp) with exec.CommandContext arguments.
// No network discovery is performed.
type CUPSAdapter struct {
	SocketPath string
	LPStat     string
	LPOptions  string
	LP         string
	Timeout    time.Duration
	seq        uint32
	client     *http.Client
}

func NewCUPS() *CUPSAdapter {
	sock := os.Getenv("PRINT54_CUPS_SOCKET")
	if sock == "" {
		sock = "/run/cups/cups.sock"
	}
	a := &CUPSAdapter{
		SocketPath: sock,
		LPStat:     "lpstat",
		LPOptions:  "lpoptions",
		LP:         "lp",
		Timeout:    15 * time.Second,
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, "unix", sock)
		},
		MaxIdleConns:    2,
		IdleConnTimeout: 30 * time.Second,
	}
	a.client = &http.Client{Transport: tr, Timeout: 12 * time.Second}
	return a
}

func (a *CUPSAdapter) Name() string { return "linux-cups" }

func (a *CUPSAdapter) timeout() time.Duration {
	if a.Timeout > 0 {
		return a.Timeout
	}
	return 15 * time.Second
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	remain := l.max - l.buf.Len()
	if remain > 0 {
		if len(p) > remain {
			l.buf.Write(p[:remain])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func runCommand(ctx context.Context, timeout time.Duration, name string, args []string, env []string) (string, string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	if env != nil {
		cmd.Env = env
	}
	stdout := &limitedBuffer{max: 256 << 10}
	stderr := &limitedBuffer{max: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return stdout.buf.String(), stderr.buf.String(), fmt.Errorf("%s timed out", name)
	}
	return stdout.buf.String(), stderr.buf.String(), err
}

func cLocaleEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if strings.HasPrefix(e, "LC_ALL=") || strings.HasPrefix(e, "LANG=") {
			continue
		}
		out = append(out, e)
	}
	return append(out, "LC_ALL=C")
}

func sanitizeDiag(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", "; ")
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}

func (a *CUPSAdapter) ippDo(ctx context.Context, op goipp.Op, add func(m *goipp.Message)) (*goipp.Message, error) {
	id := atomic.AddUint32(&a.seq, 1)
	m := goipp.NewRequest(goipp.DefaultVersion, op, id)
	m.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	m.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
	add(m)
	payload, err := m.EncodeBytes()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost:631/", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", goipp.ContentType)
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cups IPP connection failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cups IPP HTTP status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	out := &goipp.Message{}
	if err := out.DecodeBytes(data); err != nil {
		return nil, fmt.Errorf("decode IPP response: %w", err)
	}
	if goipp.Status(out.Code) != goipp.StatusOk {
		return out, fmt.Errorf("IPP error: %s", goipp.Status(out.Code).String())
	}
	return out, nil
}

func printerURI(systemName string) string {
	return "ipp://localhost/printers/" + systemName
}

func findAttr(attrs goipp.Attributes, name string) (goipp.Values, bool) {
	for _, at := range attrs {
		if at.Name == name {
			return at.Values, true
		}
	}
	return nil, false
}

func attrStrings(attrs goipp.Attributes, name string) []string {
	vals, ok := findAttr(attrs, name)
	if !ok {
		return nil
	}
	var out []string
	for _, v := range vals {
		if s, ok := v.V.(goipp.String); ok {
			ss := string(s)
			if ss != "" {
				out = append(out, ss)
			}
		}
	}
	return out
}

func attrFirstString(attrs goipp.Attributes, name string) string {
	list := attrStrings(attrs, name)
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

func attrInts(attrs goipp.Attributes, name string) []int {
	vals, ok := findAttr(attrs, name)
	if !ok {
		return nil
	}
	var out []int
	for _, v := range vals {
		switch x := v.V.(type) {
		case goipp.Integer:
			out = append(out, int(x))
		case goipp.Range:
			out = append(out, x.Lower, x.Upper)
		}
	}
	return out
}

func attrFirstInt(attrs goipp.Attributes, name string, def int) int {
	list := attrInts(attrs, name)
	if len(list) == 0 {
		return def
	}
	return list[0]
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func (a *CUPSAdapter) printerAttrs(ctx context.Context, systemName string) (goipp.Attributes, error) {
	resp, err := a.ippDo(ctx, goipp.OpGetPrinterAttributes, func(m *goipp.Message) {
		m.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(printerURI(systemName))))
		m.Operation.Add(goipp.MakeAttribute("requested-attributes", goipp.TagKeyword, goipp.String("all")))
	})
	if err != nil {
		return nil, err
	}
	return resp.Printer, nil
}

func stateFromAttrs(attrs goipp.Attributes) contracts.PrinterState {
	state := attrFirstInt(attrs, "printer-state", 0)
	reasons := attrStrings(attrs, "printer-state-reasons")
	accepting := attrFirstInt(attrs, "printer-is-accepting-jobs", 1)
	for _, r := range reasons {
		rl := strings.ToLower(r)
		if strings.Contains(rl, "offline") {
			return contracts.PrinterOffline
		}
	}
	for _, r := range reasons {
		rl := strings.ToLower(r)
		if strings.Contains(rl, "shutdown") || strings.Contains(rl, "stopped") {
			return contracts.PrinterStopped
		}
	}
	if accepting == 0 || state == 5 {
		return contracts.PrinterStopped
	}
	switch state {
	case 3:
		for _, r := range reasons {
			rl := strings.ToLower(r)
			if strings.Contains(rl, "error") || strings.Contains(rl, "media-empty") || strings.Contains(rl, "marker-supply-empty") || strings.Contains(rl, "toner-empty") || strings.Contains(rl, "jam") {
				return contracts.PrinterError
			}
		}
		return contracts.PrinterReady
	case 4:
		return contracts.PrinterBusy
	}
	return contracts.PrinterUnknown
}

func parseLPStatState(out string) contracts.PrinterState {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "is idle"):
		return contracts.PrinterReady
	case strings.Contains(low, "now printing") || strings.Contains(low, "is processing"):
		return contracts.PrinterBusy
	case strings.Contains(low, "disabled"):
		return contracts.PrinterStopped
	default:
		return contracts.PrinterUnknown
	}
}

func (a *CUPSAdapter) GetPrinterStatus(ctx context.Context, systemName string) (contracts.PrinterState, error) {
	attrs, err := a.printerAttrs(ctx, systemName)
	if err == nil && len(attrs) > 0 {
		return stateFromAttrs(attrs), nil
	}
	out, _, lerr := runCommand(ctx, 8*time.Second, a.LPStat, []string{"-p", systemName}, cLocaleEnv())
	if lerr == nil && strings.TrimSpace(out) != "" {
		return parseLPStatState(out), nil
	}
	if err != nil {
		return contracts.PrinterUnknown, err
	}
	return contracts.PrinterUnknown, lerr
}

func (a *CUPSAdapter) ListPrinters(ctx context.Context) ([]PrinterInfo, error) {
	out, errOut, err := runCommand(ctx, 10*time.Second, a.LPStat, []string{"-e"}, cLocaleEnv())
	var names []string
	if err == nil {
		for _, line := range strings.Split(out, "\n") {
			name := strings.TrimSpace(line)
			if name != "" {
				names = append(names, name)
			}
		}
	} else {
		// Fallback to parsing `lpstat -p`.
		out2, err2, err := runCommand(ctx, 10*time.Second, a.LPStat, []string{"-p"}, cLocaleEnv())
		if err != nil {
			return nil, fmt.Errorf("не удалось перечислить очереди CUPS: %s", sanitizeDiag(errOut+err2+err.Error()))
		}
		re := regexp.MustCompile(`(?m)^printer\s+(\S+)\s+is\s+`)
		for _, m := range re.FindAllStringSubmatch(out2, -1) {
			names = append(names, m[1])
		}
	}
	names = uniqueStrings(names)
	sort.Strings(names)
	infos := make([]PrinterInfo, 0, len(names))
	for _, name := range names {
		state := contracts.PrinterUnknown
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		st, serr := a.GetPrinterStatus(pctx, name)
		cancel()
		if serr == nil {
			state = st
		}
		infos = append(infos, PrinterInfo{
			OSPrinterKey: "cups:" + name,
			SystemName:   name,
			Description:  "CUPS queue " + name,
			State:        state,
		})
	}
	return infos, nil
}

var (
	ppdLabelMap = map[string]string{
		"iso_a4_210x297mm":         "A4",
		"iso_a5_148x210mm":         "A5",
		"iso_a6_105x148mm":         "A6",
		"na_letter_8.5x11in":       "Letter",
		"na_legal_8.5x14in":        "Legal",
		"na_executive_7.25x10.5in": "Executive",
		"B5":                       "B5", "A4": "A4", "A5": "A5", "A6": "A6", "Letter": "Letter", "Legal": "Legal", "Executive": "Executive",
		// PPD-only media choices (typically borderless Brother variants) that
		// CUPS does not expose through IPP media-supported.
		"BrA4_B":        "A4 (borderless)",
		"BrLetter_B":    "Letter (borderless)",
		"BrA6_B":        "A6 (borderless)",
		"BrPostC4x6_B":  "4×6″ (borderless)",
		"BrPostC4x6_S":  "4×6″",
		"BrIndexC5x8_B": "5×8″ (borderless)",
		"BrIndexC5x8_S": "5×8″",
		"BrPhotoL_B":    "3.5×5″ (borderless)",
		"BrPhotoL_S":    "3.5×5″",
		"BrPhoto2L_B":   "5×7″ (borderless)",
		"BrPhoto2L_S":   "5×7″",
		"BrHagaki_B":    "Hagaki (borderless)",
	}
	mediaSizeUM = map[string][2]int{
		"iso_a4_210x297mm":   {210000, 297000},
		"iso_a5_148x210mm":   {148000, 210000},
		"iso_a6_105x148mm":   {105000, 148000},
		"na_letter_8.5x11in": {215900, 279400},
		"na_legal_8.5x14in":  {215900, 355600},
		"A4":                 {210000, 297000}, "A5": {148000, 210000}, "A6": {105000, 148000},
		"Letter": {215900, 279400}, "Legal": {215900, 355600},
		"BrA4_B":        {210000, 297000},
		"BrLetter_B":    {215900, 279400},
		"BrA6_B":        {105000, 148000},
		"BrPostC4x6_B":  {101600, 152400},
		"BrPostC4x6_S":  {101600, 152400},
		"BrIndexC5x8_B": {127000, 203200},
		"BrIndexC5x8_S": {127000, 203200},
		"BrPhotoL_B":    {88900, 127000},
		"BrPhotoL_S":    {88900, 127000},
		"BrPhoto2L_B":   {127000, 177800},
		"BrPhoto2L_S":   {127000, 177800},
		"BrHagaki_B":    {100000, 148000},
	}
	// ppdExtraMedia lists PPD PageSize choices that are not represented in
	// IPP media-supported (CUPS leaves empty keyword slots for them on some
	// Brother queues, e.g. BrA4_B = "A4 (borderless)"). They are appended to
	// media_sizes so the user can pick them; Submit passes them as PageSize=.
	ppdExtraMedia = map[string]bool{
		"BrA4_B":        true,
		"BrLetter_B":    true,
		"BrA6_B":        true,
		"BrPostC4x6_B":  true,
		"BrPostC4x6_S":  true,
		"BrIndexC5x8_B": true,
		"BrIndexC5x8_S": true,
		"BrPhotoL_B":    true,
		"BrPhotoL_S":    true,
		"BrPhoto2L_B":   true,
		"BrPhoto2L_S":   true,
		"BrHagaki_B":    true,
	}
	qualityLabels  = map[string]string{"draft": "Черновик", "normal": "Обычное", "high": "Высокое"}
	qualityFromIPP = map[int]string{3: "draft", 4: "normal", 5: "high"}
	qualityToIPP   = map[string]int{"draft": 3, "normal": 4, "high": 5}
)

func mediaLabel(id string) string {
	if l, ok := ppdLabelMap[id]; ok {
		return l
	}
	return id
}

// appendPPDMedia adds PPD PageSize choices (most importantly borderless
// variants such as BrA4_B) that CUPS omits from IPP media-supported.
func appendPPDMedia(media []contracts.MediaSize, ppdOpts []ppdOption) []contracts.MediaSize {
	ps, ok := findPPDOption(ppdOpts, "PageSize")
	if !ok {
		return media
	}
	seen := make(map[string]bool, len(media))
	for _, m := range media {
		seen[m.ID] = true
	}
	for _, id := range ps.Values {
		if !ppdExtraMedia[id] || seen[id] {
			continue
		}
		seen[id] = true
		m := contracts.MediaSize{ID: id, Label: mediaLabel(id)}
		if dim, ok := mediaSizeUM[id]; ok {
			m.WidthUM, m.HeightUM = dim[0], dim[1]
		}
		media = append(media, m)
	}
	return media
}

func isPPDPageSize(ppdOpts []ppdOption, id string) bool {
	ps, ok := findPPDOption(ppdOpts, "PageSize")
	if !ok {
		return false
	}
	for _, v := range ps.Values {
		if v == id {
			return true
		}
	}
	return false
}

// mediaArgsFor selects the CUPS option name: PPD PageSize choices (including
// borderless Br*_B) must be passed as PageSize=ID; IPP media keywords as media=.
func mediaArgsFor(mediaID string, ppdOpts []ppdOption) []string {
	if isPPDPageSize(ppdOpts, mediaID) {
		return []string{"-o", "PageSize=" + mediaID}
	}
	return []string{"-o", "media=" + mediaID}
}

type ppdOption struct {
	Key     string
	Label   string
	Values  []string
	Default string
}

func parseLPOptions(out string) []ppdOption {
	var opts []ppdOption
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		colon := strings.Index(line, ":")
		if colon <= 0 {
			continue
		}
		left := strings.TrimSpace(line[:colon])
		right := strings.TrimSpace(line[colon+1:])
		key := left
		label := left
		if slash := strings.Index(left, "/"); slash > 0 {
			key = strings.TrimSpace(left[:slash])
			label = strings.TrimSpace(left[slash+1:])
		}
		tokens := splitPPDValues(right)
		if len(tokens) == 0 {
			continue
		}
		opt := ppdOption{Key: key, Label: label}
		for _, tok := range tokens {
			if strings.HasPrefix(tok, "*") {
				tok = strings.TrimPrefix(tok, "*")
				opt.Default = tok
			}
			if tok != "" {
				opt.Values = append(opt.Values, tok)
			}
		}
		if opt.Default == "" && len(opt.Values) > 0 {
			opt.Default = opt.Values[0]
		}
		if len(opt.Values) > 0 {
			opts = append(opts, opt)
		}
	}
	return opts
}

func splitPPDValues(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	quoteChar := byte(0)
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == quoteChar {
				inQuote = false
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '"', '\'':
			inQuote = true
			quoteChar = c
		case ' ', '\t':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

func (a *CUPSAdapter) lpoptions(ctx context.Context, systemName string) []ppdOption {
	out, _, err := runCommand(ctx, 8*time.Second, a.LPOptions, []string{"-p", systemName, "-l"}, cLocaleEnv())
	if err != nil {
		return nil
	}
	return parseLPOptions(out)
}

func findPPDOption(opts []ppdOption, key string) (ppdOption, bool) {
	for _, o := range opts {
		if o.Key == key {
			return o, true
		}
	}
	return ppdOption{}, false
}

func (a *CUPSAdapter) GetCapabilities(ctx context.Context, systemName string) (contracts.PrinterCapabilities, error) {
	attrs, ippErr := a.printerAttrs(ctx, systemName)
	ppdOpts := a.lpoptions(ctx, systemName)
	if ippErr != nil && len(ppdOpts) == 0 {
		return contracts.PrinterCapabilities{}, fmt.Errorf("не удалось получить возможности принтера: %w", ippErr)
	}
	if attrs == nil {
		attrs = goipp.Attributes{}
	}

	// Media sizes: IPP media-supported first, PPD PageSize fallback.
	var mediaIDs []string
	if ms := uniqueStrings(attrStrings(attrs, "media-supported")); len(ms) > 0 {
		for _, id := range ms {
			if strings.Contains(id, "envelope") || strings.HasPrefix(id, "na_") || strings.HasPrefix(id, "iso_") || strings.HasPrefix(id, "jis_") || strings.HasPrefix(id, "om_") || strings.HasPrefix(id, "custom") || id == "a4" || len(ms) < 200 {
				mediaIDs = append(mediaIDs, id)
			}
		}
	}
	// Ignore roll media names that are not useful for this class of printers.
	var media []contracts.MediaSize
	if len(mediaIDs) > 0 {
		seen := map[string]bool{}
		for _, id := range mediaIDs {
			if strings.Contains(id, "_roll_") || seen[id] {
				continue
			}
			seen[id] = true
			m := contracts.MediaSize{ID: id, Label: mediaLabel(id)}
			if dim, ok := mediaSizeUM[id]; ok {
				m.WidthUM = dim[0]
				m.HeightUM = dim[1]
			} else if strings.HasPrefix(id, "iso_a4") {
				m.WidthUM, m.HeightUM = 210000, 297000
			}
			media = append(media, m)
		}
	}
	if len(media) == 0 {
		if ps, ok := findPPDOption(ppdOpts, "PageSize"); ok {
			for _, v := range ps.Values {
				m := contracts.MediaSize{ID: v, Label: v}
				if dim, ok := mediaSizeUM[v]; ok {
					m.WidthUM, m.HeightUM = dim[0], dim[1]
				}
				media = append(media, m)
			}
		}
	}
	if len(media) == 0 {
		media = []contracts.MediaSize{{ID: "iso_a4_210x297mm", Label: "A4", WidthUM: 210000, HeightUM: 297000}}
	}
	// CUPS omits PPD-only choices (e.g. BrA4_B "A4 (borderless)") from IPP
	// media-supported, so merge them from lpoptions PageSize.
	media = appendPPDMedia(media, ppdOpts)
	mediaDefault := attrFirstString(attrs, "media-default")
	if mediaDefault == "" {
		if ps, ok := findPPDOption(ppdOpts, "PageSize"); ok {
			mediaDefault = ps.Default
		} else {
			mediaDefault = media[0].ID
		}
	}
	if !hasMediaID(media, mediaDefault) {
		mediaDefault = media[0].ID
	}

	// Duplex.
	var duplex []string
	validDuplex := map[string]bool{"one-sided": true, "two-sided-long-edge": true, "two-sided-short-edge": true}
	for _, d := range attrStrings(attrs, "sides-supported") {
		if validDuplex[d] {
			duplex = append(duplex, d)
		}
	}
	if len(duplex) == 0 {
		if du, ok := findPPDOption(ppdOpts, "Duplex"); ok {
			for _, v := range du.Values {
				switch v {
				case "None":
					duplex = append(duplex, "one-sided")
				case "DuplexNoTumble":
					duplex = append(duplex, "two-sided-long-edge")
				case "DuplexTumble":
					duplex = append(duplex, "two-sided-short-edge")
				}
			}
		}
	}
	if len(duplex) == 0 {
		duplex = []string{"one-sided"}
	}
	duplexDefault := attrFirstString(attrs, "sides-default")
	if !validDuplex[duplexDefault] || !containsStr(duplex, duplexDefault) {
		if hasStr(duplex, "one-sided") {
			duplexDefault = "one-sided"
		} else {
			duplexDefault = duplex[0]
		}
	}

	// Color modes.
	var colorModes []string
	validColor := map[string]bool{"monochrome": true, "color": true}
	for _, c := range attrStrings(attrs, "print-color-mode-supported") {
		if validColor[c] {
			colorModes = append(colorModes, c)
		}
	}
	if len(colorModes) == 0 {
		if cm, ok := findPPDOption(ppdOpts, "ColorModel"); ok {
			hasColor, hasMono := false, false
			for _, v := range cm.Values {
				vl := strings.ToLower(v)
				if strings.Contains(vl, "gray") || strings.Contains(vl, "grey") || vl == "black" || vl == "mono" {
					hasMono = true
				} else {
					hasColor = true
				}
			}
			if hasMono {
				colorModes = append(colorModes, "monochrome")
			}
			if hasColor {
				colorModes = append(colorModes, "color")
			}
		}
	}
	if len(colorModes) == 0 {
		colorModes = []string{"monochrome"}
	}
	colorDefault := attrFirstString(attrs, "print-color-mode-default")
	if !validColor[colorDefault] || !containsStr(colorModes, colorDefault) {
		colorDefault = colorModes[0]
	}

	// Qualities (print-quality enum 3/4/5).
	var qualities []contracts.OptionValue
	for _, q := range attrInts(attrs, "print-quality-supported") {
		if id, ok := qualityFromIPP[q]; ok {
			if !hasOptionID(qualities, id) {
				qualities = append(qualities, contracts.OptionValue{ID: id, Label: qualityLabels[id]})
			}
		}
	}
	var qualityDefault *string
	if q := attrFirstInt(attrs, "print-quality-default", 0); q != 0 {
		if id, ok := qualityFromIPP[q]; ok && hasOptionID(qualities, id) {
			vv := id
			qualityDefault = &vv
		}
	}
	if qualityDefault == nil && len(qualities) > 0 {
		vv := qualities[0].ID
		qualityDefault = &vv
	}

	// Trays.
	var trays []contracts.OptionValue
	for _, t := range uniqueStrings(attrStrings(attrs, "media-source-supported")) {
		trays = append(trays, contracts.OptionValue{ID: t, Label: trayLabel(t)})
	}
	var trayDefault *string
	if td := attrFirstString(attrs, "media-source-default"); td != "" {
		for i := range trays {
			if trays[i].ID == td {
				vv := td
				trayDefault = &vv
				_ = i
				break
			}
		}
	}
	if trayDefault == nil && len(trays) > 0 {
		vv := trays[0].ID
		trayDefault = &vv
	}

	// Orientations.
	var orientations []string
	orientations = append(orientations, "auto")
	oriSupported := attrInts(attrs, "orientation-requested-supported")
	if containsIntVal(oriSupported, 3) {
		orientations = append(orientations, "portrait")
	}
	if containsIntVal(oriSupported, 4) {
		orientations = append(orientations, "landscape")
	}
	if len(orientations) == 1 {
		// Orientation is not advertised by the queue; keep only auto.
	}
	scalings := []string{"actual", "fit"}

	maxCopies := 99
	// copies-supported may be a rangeOfInteger or integer.
	if vals, ok := findAttr(attrs, "copies-supported"); ok {
		for _, v := range vals {
			switch x := v.V.(type) {
			case goipp.Range:
				if x.Upper > 0 && x.Upper <= 9999 {
					maxCopies = x.Upper
				}
			}
		}
	}
	if maxCopies < 1 {
		maxCopies = 99
	}
	copiesDefault := attrFirstInt(attrs, "copies-default", 1)
	if copiesDefault < 1 || copiesDefault > maxCopies {
		copiesDefault = 1
	}

	// N-up: CUPS can expose number-up through PPD/custom options only. We do
	// not invent support when the queue does not advertise it.
	nupValues := []int{1}
	if nu, ok := findPPDOption(ppdOpts, "number-up"); ok {
		var vals []int
		for _, v := range nu.Values {
			if n, err := strconv.Atoi(v); err == nil && (n == 1 || n == 2 || n == 4 || n == 6 || n == 9) {
				vals = append(vals, n)
			}
		}
		if len(vals) > 0 {
			nupValues = vals
		}
	}

	// Vendor options from lpoptions -l, excluding standard options we map.
	skipKeys := map[string]bool{"PageSize": true, "ColorModel": true, "Duplex": true, "InputSlot": true, "number-up": true}
	var vendor []contracts.VendorOptionSchema
	for _, opt := range ppdOpts {
		if skipKeys[opt.Key] || opt.Key == "" {
			continue
		}
		if strings.ContainsAny(opt.Key, " \t") {
			continue
		}
		vals := make([]contracts.OptionValue, 0, len(opt.Values))
		for _, v := range opt.Values {
			vals = append(vals, contracts.OptionValue{ID: v, Label: v})
		}
		def := any(opt.Default)
		vendor = append(vendor, contracts.VendorOptionSchema{
			ID: "vendor." + opt.Key, Label: opt.Label, Type: "enum", Values: vals,
			Default: def, Advanced: true, Available: true, Editable: true, Group: "CUPS",
		})
	}

	caps := contracts.PrinterCapabilities{
		SchemaVersion: contracts.CapabilitiesSchemaVersion,
		Adapter:       "linux-cups",
		Defaults: contracts.CapabilityDefaults{
			Copies:        copiesDefault,
			Orientation:   "auto",
			Duplex:        duplexDefault,
			ColorMode:     colorDefault,
			MediaSizeID:   mediaDefault,
			Scaling:       "actual",
			QualityID:     qualityDefault,
			InputTrayID:   trayDefault,
			NUp:           1,
			Collate:       boolPtr(true),
			VendorOptions: defaultsMap(vendor),
		},
		Standard: contracts.StandardCapabilities{
			MediaSizes:   media,
			DuplexModes:  duplex,
			ColorModes:   colorModes,
			Qualities:    qualities,
			InputTrays:   trays,
			Orientations: orientations,
			Scalings:     scalings,
			MaxCopies:    maxCopies,
			NUpValues:    nupValues,
		},
		VendorOptions: vendor,
	}
	caps.Seal()
	return caps, nil
}

func defaultsMap(vendor []contracts.VendorOptionSchema) map[string]any {
	m := make(map[string]any, len(vendor))
	for _, v := range vendor {
		if v.Available {
			m[v.ID] = v.Default
		}
	}
	return m
}

func boolPtr(b bool) *bool { return &b }

func trayLabel(id string) string {
	switch id {
	case "auto":
		return "Авто"
	case "main":
		return "Основной лоток"
	case "rear":
		return "Задний лоток"
	case "tray-1":
		return "Лоток 1"
	case "tray-2":
		return "Лоток 2"
	}
	return id
}

func hasMediaID(list []contracts.MediaSize, id string) bool {
	for _, m := range list {
		if m.ID == id {
			return true
		}
	}
	return false
}
func hasOptionID(list []contracts.OptionValue, id string) bool {
	for _, o := range list {
		if o.ID == id {
			return true
		}
	}
	return false
}
func containsStr(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
func hasStr(list []string, v string) bool { return containsStr(list, v) }
func containsIntVal(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (a *CUPSAdapter) Submit(ctx context.Context, sub Submission) (string, error) {
	caps, err := a.GetCapabilities(ctx, sub.PrinterSystemName)
	if err != nil {
		return "", fmt.Errorf("не удалось проверить возможности принтера: %w", err)
	}
	validated, verr := contracts.ValidateSettings(caps, sub.Settings, sub.PageCount)
	if verr != nil {
		return "", fmt.Errorf("настройки не прошли проверку: %w", verr)
	}
	prepared, cleanup, err := preparePDF(ctx, sub.PDFPath, validated, sub.PageCount)
	if err != nil {
		return "", err
	}
	defer cleanup()

	ppdOpts := a.lpoptions(ctx, sub.PrinterSystemName)
	args := []string{"-d", sub.PrinterSystemName, "-t", safeTitle(sub.Title), "-n", strconv.Itoa(validated.Copies)}
	args = append(args, mediaArgsFor(validated.MediaSizeID, ppdOpts)...)
	if validated.Duplex != "" {
		args = append(args, "-o", "sides="+validated.Duplex)
	}
	if validated.ColorMode != "" {
		args = append(args, "-o", "print-color-mode="+validated.ColorMode)
	}
	if validated.QualityID != nil {
		if q, ok := qualityToIPP[*validated.QualityID]; ok {
			args = append(args, "-o", "print-quality="+strconv.Itoa(q))
		}
	}
	if validated.Orientation == "portrait" {
		args = append(args, "-o", "orientation-requested=3")
	} else if validated.Orientation == "landscape" {
		args = append(args, "-o", "orientation-requested=4")
	}
	if validated.Scaling == "fit" {
		args = append(args, "-o", "fit-to-page")
	}
	if validated.InputTrayID != nil && *validated.InputTrayID != "" {
		args = append(args, "-o", "media-source="+*validated.InputTrayID)
	}
	if validated.NUp > 1 && containsIntVal(caps.Standard.NUpValues, validated.NUp) {
		args = append(args, "-o", "number-up="+strconv.Itoa(validated.NUp))
	}
	if validated.Copies > 1 {
		if validated.Collate {
			args = append(args, "-o", "collate=true")
		} else {
			args = append(args, "-o", "collate=false")
		}
	}
	schemas := map[string]contracts.VendorOptionSchema{}
	for _, sc := range caps.VendorOptions {
		schemas[sc.ID] = sc
	}
	// Deterministic option order for logs/diagnostics.
	keys := make([]string, 0, len(validated.VendorOptions))
	for k := range validated.VendorOptions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, id := range keys {
		sc, ok := schemas[id]
		if !ok || !sc.Available || !sc.Editable {
			continue
		}
		key := strings.TrimPrefix(id, "vendor.")
		if !strings.HasPrefix(id, "vendor.") || key == "" || strings.ContainsAny(key, " ") {
			continue
		}
		// Only pass values that are explicitly exposed by the snapshot.
		val := fmt.Sprint(validated.VendorOptions[id])
		allowed := false
		for _, ov := range sc.Values {
			if ov.ID == val {
				allowed = true
				break
			}
		}
		if !allowed {
			continue
		}
		args = append(args, "-o", key+"="+val)
	}
	args = append(args, prepared)

	stdout, stderr, err := runCommand(ctx, a.timeout(), a.LP, args, cLocaleEnv())
	if err != nil {
		msg := sanitizeDiag(stderr)
		if msg == "" {
			msg = sanitizeDiag(err.Error())
		}
		return "", fmt.Errorf("CUPS отклонил задание: %s", msg)
	}
	re := regexp.MustCompile(`request id is (\S+)`)
	m := re.FindStringSubmatch(stdout)
	if len(m) < 2 {
		// Fallback: last non-empty token (some locales print differently).
		fields := strings.Fields(stdout)
		if len(fields) == 0 {
			return "", fmt.Errorf("CUPS не вернул идентификатор задания: %s", sanitizeDiag(stdout))
		}
		return fields[len(fields)-1], nil
	}
	return strings.TrimSpace(m[1]), nil
}

func numericJobID(osJobID string) (int, error) {
	s := strings.TrimSpace(osJobID)
	if i := strings.LastIndex(s, "-"); i >= 0 {
		s = s[i+1:]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("некорректный идентификатор задания CUPS %q", osJobID)
	}
	return n, nil
}

func (a *CUPSAdapter) GetJobStatus(ctx context.Context, systemName, osJobID string) (JobStatus, error) {
	jobNum, err := numericJobID(osJobID)
	if err != nil {
		return JobStatus{}, err
	}
	resp, err := a.ippDo(ctx, goipp.OpGetJobAttributes, func(m *goipp.Message) {
		m.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(printerURI(systemName))))
		m.Operation.Add(goipp.MakeAttribute("job-id", goipp.TagInteger, goipp.Integer(jobNum)))
		m.Operation.Add(goipp.MakeAttribute("requested-attributes", goipp.TagKeyword, goipp.String("job-state")))
		m.Operation.Add(goipp.MakeAttribute("requested-attributes", goipp.TagKeyword, goipp.String("job-state-reasons")))
		m.Operation.Add(goipp.MakeAttribute("requested-attributes", goipp.TagKeyword, goipp.String("job-state-message")))
	})
	if err != nil {
		// If CUPS no longer knows the job, report unknown; the service will
		// keep polling until its explicit timeout and then flag uncertainty.
		if resp != nil && (goipp.Status(resp.Code) == goipp.StatusErrorNotFound || goipp.Status(resp.Code) == goipp.StatusErrorGone) {
			return JobStatus{State: JobUnknown, Raw: map[string]any{"ipp_status": goipp.Status(resp.Code).String()}, Message: "задание не найдено в CUPS"}, nil
		}
		return JobStatus{}, err
	}
	attrs := resp.Job
	stateCode := attrFirstInt(attrs, "job-state", 0)
	reasons := attrStrings(attrs, "job-state-reasons")
	msg := attrFirstString(attrs, "job-state-message")
	status := JobStatus{Raw: map[string]any{"job_state": stateCode, "job_state_reasons": reasons}, Message: msg}
	switch stateCode {
	case 3, 4:
		status.State = JobQueued
	case 5, 6:
		status.State = JobProcessing
	case 7:
		status.State = JobCancelled
	case 8:
		status.State = JobFailed
		if status.Message == "" {
			status.Message = "CUPS сообщил об аварийном завершении задания (aborted)"
		}
	case 9:
		status.State = JobCompleted
	default:
		status.State = JobUnknown
	}
	if status.State == JobFailed && len(reasons) > 0 {
		status.Raw["reasons"] = reasons
	}
	return status, nil
}

func (a *CUPSAdapter) Cancel(ctx context.Context, systemName, osJobID string) error {
	jobNum, err := numericJobID(osJobID)
	if err != nil {
		return err
	}
	resp, err := a.ippDo(ctx, goipp.OpCancelJob, func(m *goipp.Message) {
		m.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(printerURI(systemName))))
		m.Operation.Add(goipp.MakeAttribute("job-id", goipp.TagInteger, goipp.Integer(jobNum)))
	})
	if err != nil {
		if resp != nil {
			return fmt.Errorf("CUPS не отменил задание: %s", goipp.Status(resp.Code).String())
		}
		return err
	}
	return nil
}

// CapabilitiesJSON is a helper for debug/testing.
func (a *CUPSAdapter) CapabilitiesJSON(ctx context.Context, systemName string) ([]byte, error) {
	caps, err := a.GetCapabilities(ctx, systemName)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(caps, "", "  ")
}
