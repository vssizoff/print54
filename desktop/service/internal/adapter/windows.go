//go:build windows

package adapter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"printsystem/contracts"
)

// WindowsAdapter enumerates locally installed queues through winspool.drv,
// reads driver capabilities via DeviceCapabilities/DocumentProperties, and
// prints PDF jobs by rendering pages with WinRT Windows.Data.Pdf and drawing
// them to the spooler queue through a GDI print DC configured with the
// validated DEVMODE. Job status and cancellation use winspool job APIs. No
// network discovery is performed.
type WindowsAdapter struct{}

func NewWindows() *WindowsAdapter { return &WindowsAdapter{} }

func NewPlatform() PrinterAdapter { return NewWindows() }

func (a *WindowsAdapter) Name() string { return "windows-spooler" }

var (
	winspool                = syscall.NewLazyDLL("winspool.drv")
	procEnumPrintersW       = winspool.NewProc("EnumPrintersW")
	procOpenPrinterW        = winspool.NewProc("OpenPrinterW")
	procClosePrinter        = winspool.NewProc("ClosePrinter")
	procGetPrinterW         = winspool.NewProc("GetPrinterW")
	procDeviceCapabilitiesW = winspool.NewProc("DeviceCapabilitiesW")
	procDocumentPropertiesW = winspool.NewProc("DocumentPropertiesW")
)

const (
	printerEnumLocal       = 0x00000002
	printerEnumConnections = 0x00000004
	printerAccessQuery     = 0x00000008
	printerInfoLevel2      = 2
)

// DeviceCapabilitiesW capability selectors.
const (
	dcPapers      = 2
	dcPaperSize   = 3
	dcBins        = 6
	dcDuplex      = 7
	dcBinNames    = 12
	dcPaperNames  = 16
	dcOrientation = 17
	dcCopies      = 18
	dcColorDevice = 32
)

// DocumentPropertiesW mode and DEVMODE field masks.
const (
	dmOutBuffer     = 0x00000002
	dmOrientation   = 0x00000001
	dmPaperSize     = 0x00000002
	dmCopies        = 0x00000100
	dmDefaultSource = 0x00000200
	dmPrintQuality  = 0x00000400
	dmColor         = 0x00000800
	dmDuplex        = 0x00001000
	dmCollate       = 0x00008000
)

const (
	dmOrientPortrait  = 1
	dmOrientLandscape = 2
	dmColorMonochrome = 1
	dmColorColor      = 2
	dmDupSimplex      = 1
	dmDupVertical     = 2
	dmDupHorizontal   = 3
)

const (
	paperNameLen = 64
	binNameLen   = 24
	maxListCount = 4096
)

// printerInfo2 mirrors the Windows PRINTER_INFO_2W structure. The layout
// matters: EnumPrintersW returns an array of these structures followed by
// pointed-to strings. A missing field (such as pSecurityDescriptor) shifts
// every following field and the array stride, which previously corrupted
// pointers and crashed the service on startup.
type printerInfo2 struct {
	ServerName         *uint16
	PrinterName        *uint16
	ShareName          *uint16
	PortName           *uint16
	DriverName         *uint16
	Comment            *uint16
	Location           *uint16
	DevMode            unsafe.Pointer
	SepFile            *uint16
	PrintProc          *uint16
	Datatype           *uint16
	Parameters         *uint16
	SecurityDescriptor unsafe.Pointer
	Attributes         uint32
	Priority           uint32
	DefaultPrio        uint32
	StartTime          uint32
	UntilTime          uint32
	Status             uint32
	Jobs               uint32
	AveragePPM         uint32
}

// devModeW mirrors DEVMODEW on Windows. It contains no pointers, so the layout
// is identical on 32- and 64-bit builds.
type devModeW struct {
	DeviceName       [32]uint16
	SpecVersion      uint16
	DriverVersion    uint16
	Size             uint16
	DriverExtra      uint16
	Fields           uint32
	Orientation      int16
	PaperSize        int16
	PaperLength      int16
	PaperWidth       int16
	Scale            int16
	Copies           int16
	DefaultSource    int16
	PrintQuality     int16
	Color            int16
	Duplex           int16
	YResolution      int16
	TTOption         int16
	Collate          int16
	FormName         [32]uint16
	LogPixels        uint16
	BitsPerPel       uint32
	PelsWidth        uint32
	PelsHeight       uint32
	DisplayFlags     uint32
	DisplayFrequency uint32
	ICMMethod        uint32
	ICMIntent        uint32
	MediaType        uint32
	DitherType       uint32
	Reserved1        uint32
	Reserved2        uint32
	PanningWidth     uint32
	PanningHeight    uint32
}

type winPoint struct {
	X int32
	Y int32
}

type localPrinterInfo struct {
	Name       string
	PortName   string
	Status     uint32
	Attributes uint32
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	var buf []uint16
	for i := 0; ; i++ {
		ch := *(*uint16)(unsafe.Add(unsafe.Pointer(p), i*2))
		if ch == 0 {
			break
		}
		buf = append(buf, ch)
	}
	return string(utf16.Decode(buf))
}

func utf16SliceToString(buf []uint16) string {
	n := len(buf)
	for i, ch := range buf {
		if ch == 0 {
			n = i
			break
		}
	}
	return string(utf16.Decode(buf[:n]))
}

func enumLocalPrinters() ([]localPrinterInfo, error) {
	var needed, returned uint32
	r1, _, e1 := procEnumPrintersW.Call(printerEnumLocal, 0, printerInfoLevel2, 0, 0, uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&returned)))
	_ = r1
	if needed == 0 {
		// Empty or error.
		if e1 != syscall.Errno(0) && e1 != syscall.ERROR_INSUFFICIENT_BUFFER {
			return nil, fmt.Errorf("EnumPrintersW: %w", e1)
		}
		return nil, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		buf := make([]byte, needed+4096)
		r, _, e := procEnumPrintersW.Call(printerEnumLocal, 0, printerInfoLevel2, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&returned)))
		if r == 0 {
			if e == syscall.ERROR_INSUFFICIENT_BUFFER {
				continue
			}
			return nil, fmt.Errorf("EnumPrintersW: %w", e)
		}
		out := make([]localPrinterInfo, 0, returned)
		base := uintptr(unsafe.Pointer(&buf[0]))
		size := unsafe.Sizeof(printerInfo2{})
		for i := uint32(0); i < returned; i++ {
			p := (*printerInfo2)(unsafe.Pointer(base + uintptr(i)*size))
			// Copy everything we need out of the API buffer before it is freed.
			out = append(out, localPrinterInfo{
				Name:       utf16PtrToString(p.PrinterName),
				PortName:   utf16PtrToString(p.PortName),
				Status:     p.Status,
				Attributes: p.Attributes,
			})
		}
		return out, nil
	}
	return nil, errors.New("EnumPrintersW: не удалось получить буфер")
}

func windowsState(status uint32, attrs uint32) contracts.PrinterState {
	// PRINTER_ATTRIBUTE_WORK_OFFLINE = 0x400
	if attrs&0x400 != 0 {
		return contracts.PrinterOffline
	}
	switch status {
	case 0:
		return contracts.PrinterReady
	case 0x00000010: // PRINTER_STATUS_PAUSED
		return contracts.PrinterStopped
	case 0x00000080: // PRINTER_STATUS_OFFLINE
		return contracts.PrinterOffline
	case 0x00000002, 0x00000400: // ERROR / PAPER_JAM
		return contracts.PrinterError
	}
	if status&0x00000010 != 0 {
		return contracts.PrinterStopped
	}
	if status&0x00000080 != 0 {
		return contracts.PrinterOffline
	}
	if status != 0 {
		return contracts.PrinterError
	}
	return contracts.PrinterReady
}

func (a *WindowsAdapter) ListPrinters(ctx context.Context) ([]PrinterInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	items, err := enumLocalPrinters()
	if err != nil {
		return nil, err
	}
	out := make([]PrinterInfo, 0, len(items))
	for _, it := range items {
		name := it.Name
		if name == "" {
			continue
		}
		out = append(out, PrinterInfo{
			OSPrinterKey: "win:" + name,
			SystemName:   name,
			Description:  "Windows spooler queue " + name,
			State:        windowsState(it.Status, it.Attributes),
		})
	}
	return out, nil
}

func openWindowsPrinter(name string) (uintptr, error) {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	var handle uintptr
	r, _, e := procOpenPrinterW.Call(uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&handle)), 0)
	if r == 0 {
		if e == syscall.Errno(0) {
			return 0, fmt.Errorf("OpenPrinterW(%s): не удалось открыть очередь", name)
		}
		return 0, fmt.Errorf("OpenPrinterW(%s): %w", name, e)
	}
	return handle, nil
}

func closeWindowsPrinter(handle uintptr) {
	if handle != 0 {
		_, _, _ = procClosePrinter.Call(handle)
	}
}

func readWindowsDevMode(handle uintptr, name string) (devModeW, error) {
	var out devModeW
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return out, err
	}
	rawSize, _, e := procDocumentPropertiesW.Call(0, handle, uintptr(unsafe.Pointer(namePtr)), 0, 0, 0)
	size := int(int32(uint32(rawSize)))
	if size < int(unsafe.Sizeof(devModeW{})) {
		if size < 0 && e != syscall.Errno(0) {
			return out, fmt.Errorf("DocumentPropertiesW(%s) size: %w", name, e)
		}
		return out, fmt.Errorf("DocumentPropertiesW(%s): драйвер не вернул DEVMODE (size=%d)", name, size)
	}
	if size > 1<<20 {
		return out, fmt.Errorf("DocumentPropertiesW(%s): слишком большой DEVMODE (%d байт)", name, size)
	}
	buf := make([]byte, size)
	raw, _, _ := procDocumentPropertiesW.Call(0, handle, uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&buf[0])), 0, dmOutBuffer)
	rc := int(int32(uint32(raw)))
	if rc < 0 {
		return out, fmt.Errorf("DocumentPropertiesW(%s) get: код %d", name, rc)
	}
	out = *(*devModeW)(unsafe.Pointer(&buf[0]))
	return out, nil
}

func windowsDeviceCapabilities(name, port string, capability uint16, output unsafe.Pointer, devMode *devModeW) int {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return -1
	}
	portPtr, err := syscall.UTF16PtrFromString(port)
	if err != nil {
		return -1
	}
	var dmPtr uintptr
	if devMode != nil {
		dmPtr = uintptr(unsafe.Pointer(devMode))
	}
	var outPtr uintptr
	if output != nil {
		outPtr = uintptr(output)
	}
	r, _, _ := procDeviceCapabilitiesW.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(portPtr)),
		uintptr(capability),
		outPtr,
		dmPtr,
	)
	return int(int32(uint32(r)))
}

func queryWindowsUint16List(name, port string, capability uint16, devMode *devModeW) []uint16 {
	count := windowsDeviceCapabilities(name, port, capability, nil, devMode)
	if count <= 0 || count > maxListCount {
		return nil
	}
	buf := make([]uint16, count)
	got := windowsDeviceCapabilities(name, port, capability, unsafe.Pointer(&buf[0]), devMode)
	if got <= 0 {
		return nil
	}
	if got < len(buf) {
		buf = buf[:got]
	}
	return buf
}

func queryWindowsFixedStrings(name, port string, capability uint16, count int, width int, devMode *devModeW) []string {
	if count <= 0 || count > maxListCount {
		return nil
	}
	buf := make([]uint16, count*width)
	got := windowsDeviceCapabilities(name, port, capability, unsafe.Pointer(&buf[0]), devMode)
	if got <= 0 {
		return nil
	}
	if got > count {
		got = count
	}
	out := make([]string, got)
	for i := 0; i < got; i++ {
		out[i] = strings.TrimSpace(utf16SliceToString(buf[i*width : (i+1)*width]))
	}
	return out
}

func queryWindowsPaperSizes(name, port string, count int, devMode *devModeW) []winPoint {
	if count <= 0 || count > maxListCount {
		return nil
	}
	buf := make([]winPoint, count)
	got := windowsDeviceCapabilities(name, port, dcPaperSize, unsafe.Pointer(&buf[0]), devMode)
	if got <= 0 {
		return nil
	}
	if got < len(buf) {
		buf = buf[:got]
	}
	return buf
}

func windowsPaperID(paper int) string {
	switch paper {
	case 1:
		return "na_letter_8.5x11in"
	case 5:
		return "na_legal_8.5x14in"
	case 8:
		return "iso_a3_297x420mm"
	case 9:
		return "iso_a4_210x297mm"
	case 11:
		return "iso_a5_148x210mm"
	case 13:
		return "jis_b5_182x257mm"
	default:
		return fmt.Sprintf("win_paper_%d", paper)
	}
}

func windowsPaperLabel(paper int) string {
	switch paper {
	case 1:
		return "Letter"
	case 5:
		return "Legal"
	case 8:
		return "A3"
	case 9:
		return "A4"
	case 11:
		return "A5"
	case 13:
		return "B5"
	default:
		return ""
	}
}

func windowsQuality(quality int16) (string, string, bool) {
	switch quality {
	case -1:
		return "draft", "Черновик", true
	case -2:
		return "low", "Низкое", true
	case -3:
		return "medium", "Среднее", true
	case -4:
		return "high", "Высокое", true
	default:
		if quality > 0 {
			return fmt.Sprintf("dpi-%d", quality), fmt.Sprintf("%d dpi", quality), true
		}
		return "", "", false
	}
}

func windowsBoolPtr(v bool) *bool { return &v }

func containsWindowsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func buildWindowsCapabilities(systemName, port string, dm devModeW) (contracts.PrinterCapabilities, error) {
	// Media sizes.
	papers := queryWindowsUint16List(systemName, port, dcPapers, &dm)
	paperNames := queryWindowsFixedStrings(systemName, port, dcPaperNames, len(papers), paperNameLen, &dm)
	paperSizes := queryWindowsPaperSizes(systemName, port, len(papers), &dm)
	media := make([]contracts.MediaSize, 0, len(papers))
	seenMedia := map[string]bool{}
	for i, paper := range papers {
		pid := int(paper)
		if pid <= 0 {
			continue
		}
		id := windowsPaperID(pid)
		if seenMedia[id] {
			continue
		}
		seenMedia[id] = true
		label := ""
		if i < len(paperNames) {
			label = paperNames[i]
		}
		if label == "" {
			label = windowsPaperLabel(pid)
		}
		if label == "" {
			label = fmt.Sprintf("Формат #%d", pid)
		}
		m := contracts.MediaSize{ID: id, Label: label}
		if i < len(paperSizes) && paperSizes[i].X > 0 && paperSizes[i].Y > 0 {
			// DC_PAPERSIZE dimensions are in tenths of a millimeter.
			m.WidthUM = int(paperSizes[i].X) * 100
			m.HeightUM = int(paperSizes[i].Y) * 100
		}
		media = append(media, m)
	}
	if len(media) == 0 && dm.PaperSize > 0 {
		pid := int(dm.PaperSize)
		label := windowsPaperLabel(pid)
		if label == "" {
			label = fmt.Sprintf("Формат #%d", pid)
		}
		media = append(media, contracts.MediaSize{ID: windowsPaperID(pid), Label: label})
	}
	if len(media) == 0 {
		return contracts.PrinterCapabilities{}, fmt.Errorf("Windows: драйвер %q не сообщил поддерживаемые размеры бумаги через DeviceCapabilities/DEVMODE", systemName)
	}

	mediaDefault := ""
	if dm.Fields&dmPaperSize != 0 && dm.PaperSize > 0 {
		want := windowsPaperID(int(dm.PaperSize))
		if seenMedia[want] || len(media) == 1 {
			mediaDefault = want
		}
	}
	if mediaDefault == "" {
		mediaDefault = media[0].ID
	}
	if !seenMedia[mediaDefault] {
		mediaDefault = media[0].ID
	}

	// Duplex.
	duplexModes := []string{"one-sided"}
	dcDup := windowsDeviceCapabilities(systemName, port, dcDuplex, nil, &dm)
	if dcDup > 0 || dm.Duplex == dmDupVertical || dm.Duplex == dmDupHorizontal {
		duplexModes = append(duplexModes, "two-sided-long-edge", "two-sided-short-edge")
	}
	duplexDefault := "one-sided"
	if dm.Fields&dmDuplex != 0 {
		switch dm.Duplex {
		case dmDupVertical:
			duplexDefault = "two-sided-long-edge"
		case dmDupHorizontal:
			duplexDefault = "two-sided-short-edge"
		}
	}
	if !containsWindowsString(duplexModes, duplexDefault) {
		duplexDefault = "one-sided"
	}

	// Color modes.
	colorModes := []string{"monochrome"}
	colorDevice := windowsDeviceCapabilities(systemName, port, dcColorDevice, nil, &dm) > 0
	if colorDevice || (dm.Fields&dmColor != 0 && dm.Color == dmColorColor) {
		colorModes = append(colorModes, "color")
	}
	colorDefault := "monochrome"
	if dm.Fields&dmColor != 0 && dm.Color == dmColorColor && containsWindowsString(colorModes, "color") {
		colorDefault = "color"
	}

	// Orientations.
	orientations := []string{"auto", "portrait"}
	if windowsDeviceCapabilities(systemName, port, dcOrientation, nil, &dm) != 0 || dm.Orientation == dmOrientLandscape {
		orientations = append(orientations, "landscape")
	}
	orientationDefault := "auto"
	if dm.Fields&dmOrientation != 0 {
		switch dm.Orientation {
		case dmOrientPortrait:
			orientationDefault = "portrait"
		case dmOrientLandscape:
			orientationDefault = "landscape"
		}
	}
	if !containsWindowsString(orientations, orientationDefault) {
		orientationDefault = "auto"
	}

	// Qualities: the driver default from DEVMODE is the only value we can
	// safely read without parsing PrintCapabilities; list just that default.
	qualities := make([]contracts.OptionValue, 0, 1)
	var qualityDefault *string
	if dm.Fields&dmPrintQuality != 0 {
		if id, label, ok := windowsQuality(dm.PrintQuality); ok {
			qualities = append(qualities, contracts.OptionValue{ID: id, Label: label})
			v := id
			qualityDefault = &v
		}
	}

	// Input trays.
	bins := queryWindowsUint16List(systemName, port, dcBins, &dm)
	binNames := queryWindowsFixedStrings(systemName, port, dcBinNames, len(bins), binNameLen, &dm)
	trays := make([]contracts.OptionValue, 0, len(bins))
	seenTrays := map[string]bool{}
	for i, bin := range bins {
		id := fmt.Sprintf("win_bin_%d", int(bin))
		if seenTrays[id] {
			continue
		}
		seenTrays[id] = true
		label := ""
		if i < len(binNames) {
			label = binNames[i]
		}
		if label == "" {
			label = fmt.Sprintf("Лоток #%d", int(bin))
		}
		trays = append(trays, contracts.OptionValue{ID: id, Label: label})
	}
	var trayDefault *string
	if dm.Fields&dmDefaultSource != 0 && dm.DefaultSource > 0 {
		want := fmt.Sprintf("win_bin_%d", int(dm.DefaultSource))
		if seenTrays[want] {
			v := want
			trayDefault = &v
		}
	}
	if trayDefault == nil && len(trays) > 0 {
		v := trays[0].ID
		trayDefault = &v
	}

	// Copies.
	maxCopies := windowsDeviceCapabilities(systemName, port, dcCopies, nil, &dm)
	if maxCopies < 1 || maxCopies > 9999 {
		maxCopies = 99
	}
	copiesDefault := 1
	if dm.Fields&dmCopies != 0 && dm.Copies >= 1 && int(dm.Copies) <= maxCopies {
		copiesDefault = int(dm.Copies)
	}

	caps := contracts.PrinterCapabilities{
		SchemaVersion: contracts.CapabilitiesSchemaVersion,
		Adapter:       "windows-spooler",
		Defaults: contracts.CapabilityDefaults{
			Copies:        copiesDefault,
			Orientation:   orientationDefault,
			Duplex:        duplexDefault,
			ColorMode:     colorDefault,
			MediaSizeID:   mediaDefault,
			Scaling:       "actual",
			QualityID:     qualityDefault,
			InputTrayID:   trayDefault,
			NUp:           1,
			Collate:       windowsBoolPtr(true),
			VendorOptions: map[string]any{},
		},
		Standard: contracts.StandardCapabilities{
			MediaSizes:   media,
			DuplexModes:  duplexModes,
			ColorModes:   colorModes,
			Qualities:    qualities,
			InputTrays:   trays,
			Orientations: orientations,
			Scalings:     []string{"actual", "fit"},
			MaxCopies:    maxCopies,
			NUpValues:    []int{1},
		},
		VendorOptions: []contracts.VendorOptionSchema{},
	}
	return caps, nil
}

type windowsCapabilitiesResult struct {
	caps contracts.PrinterCapabilities
	err  error
}

func windowsCapabilities(ctx context.Context, systemName string) (contracts.PrinterCapabilities, error) {
	if err := ctx.Err(); err != nil {
		return contracts.PrinterCapabilities{}, err
	}
	if strings.TrimSpace(systemName) == "" {
		return contracts.PrinterCapabilities{}, errors.New("Windows: пустое имя очереди печати")
	}
	items, err := enumLocalPrinters()
	if err != nil {
		return contracts.PrinterCapabilities{}, err
	}
	var info localPrinterInfo
	found := false
	for _, it := range items {
		if it.Name == systemName {
			info = it
			found = true
			break
		}
	}
	if !found {
		return contracts.PrinterCapabilities{}, fmt.Errorf("очередь не найдена: %s", systemName)
	}
	handle, err := openWindowsPrinter(systemName)
	if err != nil {
		return contracts.PrinterCapabilities{}, err
	}
	defer closeWindowsPrinter(handle)
	dm, err := readWindowsDevMode(handle, systemName)
	if err != nil {
		return contracts.PrinterCapabilities{}, err
	}
	caps, err := buildWindowsCapabilities(systemName, info.PortName, dm)
	if err != nil {
		return contracts.PrinterCapabilities{}, err
	}
	caps.Seal()
	return caps, nil
}

func (a *WindowsAdapter) GetCapabilities(ctx context.Context, systemName string) (contracts.PrinterCapabilities, error) {
	// DocumentProperties/DeviceCapabilities can block on legacy drivers or
	// disconnected network queues, so run them outside the caller's deadline.
	done := make(chan windowsCapabilitiesResult, 1)
	go func() {
		caps, err := windowsCapabilities(ctx, systemName)
		done <- windowsCapabilitiesResult{caps: caps, err: err}
	}()
	select {
	case <-ctx.Done():
		return contracts.PrinterCapabilities{}, fmt.Errorf("Windows: получение возможностей драйвера прервано: %w", ctx.Err())
	case res := <-done:
		if res.err != nil {
			return contracts.PrinterCapabilities{}, res.err
		}
		return res.caps, nil
	}
}

func (a *WindowsAdapter) GetPrinterStatus(ctx context.Context, systemName string) (contracts.PrinterState, error) {
	if err := ctx.Err(); err != nil {
		return contracts.PrinterUnknown, err
	}
	items, err := enumLocalPrinters()
	if err != nil {
		return contracts.PrinterUnknown, err
	}
	for _, it := range items {
		if it.Name == systemName {
			return windowsState(it.Status, it.Attributes), nil
		}
	}
	return contracts.PrinterUnknown, fmt.Errorf("очередь не найдена: %s", systemName)
}

var _ = printerEnumConnections
var _ = printerAccessQuery
var _ = printerInfoLevel2
var _ = procGetPrinterW
