//go:build windows

package adapter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"printsystem/contracts"
)

var (
	procGetJobW          = winspool.NewProc("GetJobW")
	procSetJobW          = winspool.NewProc("SetJobW")

	gdi32                  = syscall.NewLazyDLL("gdi32.dll")
	procCreateDCW          = gdi32.NewProc("CreateDCW")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
	procStartDocW          = gdi32.NewProc("StartDocW")
	procEndDoc             = gdi32.NewProc("EndDoc")
	procAbortDoc           = gdi32.NewProc("AbortDoc")
	procStartPage          = gdi32.NewProc("StartPage")
	procEndPage            = gdi32.NewProc("EndPage")
	procStretchDIBits      = gdi32.NewProc("StretchDIBits")
	procPatBlt             = gdi32.NewProc("PatBlt")
	procGetDeviceCaps      = gdi32.NewProc("GetDeviceCaps")
	procSetStretchBltMode  = gdi32.NewProc("SetStretchBltMode")
	procSetBrushOrgEx      = gdi32.NewProc("SetBrushOrgEx")
)

const (
	dmInBuffer     = 0x00000008
	dmInOutBuffer  = dmInBuffer | dmOutBuffer

	printerAllAccess = 0x000F000C
	printerUseAccess = 0x00000008

	jobInfoLevel1 = 1

	jobControlCancel = 2

	paperDefault = 0

	capHorzRes     = 8
	capVertRes     = 10
	capLogPixelsX  = 88
	capLogPixelsY  = 90

	dibRGBColors = 0
	srcCopy      = 0x00CC0020
	whiteness    = 0x00FF0062
	halftoneMode = 4

	winErrInvalidParameter   = syscall.Errno(87)
	winErrInsufficientBuffer = syscall.Errno(122)
	winErrNotFound           = syscall.Errno(1168)

	// JOB_STATUS_* flags returned by GetJobW.
	jobStatusPaused          = 0x00000001
	jobStatusError           = 0x00000002
	jobStatusDeleting        = 0x00000004
	jobStatusSpooling        = 0x00000008
	jobStatusPrinting        = 0x00000010
	jobStatusOffline         = 0x00000020
	jobStatusPaperOut        = 0x00000040
	jobStatusPrinted         = 0x00000080
	jobStatusDeleted         = 0x00000100
	jobStatusBlockedDevQ     = 0x00000200
	jobStatusUserIntervent   = 0x00000400
	jobStatusRestart         = 0x00000800
	jobStatusComplete        = 0x00001000
	jobStatusRetained        = 0x00002000
)

type printerDefaultsW struct {
	Datatype      *uint16
	DevMode       unsafe.Pointer
	DesiredAccess uint32
}

type docInfo1W struct {
	DocName    *uint16
	OutputFile *uint16
	Datatype   *uint16
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [1]uint32
}

// jobInfo1W mirrors JOB_INFO_1W. uintptr fields let Go insert the same
// alignment padding as the C structure on both 32- and 64-bit builds.
type jobInfo1W struct {
	JobID        uint32
	PrinterName  uintptr
	MachineName  uintptr
	UserName     uintptr
	Document     uintptr
	Datatype     uintptr
	StatusString uintptr
	Status       uint32
	Priority     uint32
	Position     uint32
	TotalPages   uint32
	PagesPrinted uint32
}

type printRect struct {
	X int
	Y int
	W int
	H int
}

func openWindowsPrinterAccess(name string, access uint32) (uintptr, error) {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	defaults := printerDefaultsW{DesiredAccess: access}
	var handle uintptr
	r, _, e := procOpenPrinterW.Call(
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(&handle)),
		uintptr(unsafe.Pointer(&defaults)),
	)
	if r == 0 {
		if e == syscall.Errno(0) {
			return 0, fmt.Errorf("OpenPrinterW(%s): не удалось открыть очередь", name)
		}
		return 0, fmt.Errorf("OpenPrinterW(%s): %w", name, e)
	}
	return handle, nil
}

func readWindowsDevModeBuffer(handle uintptr, name string) ([]byte, devModeW, error) {
	var out devModeW
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, out, err
	}
	rawSize, _, e := procDocumentPropertiesW.Call(0, handle, uintptr(unsafe.Pointer(namePtr)), 0, 0, 0)
	size := int(int32(uint32(rawSize)))
	if size < int(unsafe.Sizeof(devModeW{})) {
		if size < 0 && e != syscall.Errno(0) {
			return nil, out, fmt.Errorf("DocumentPropertiesW(%s) size: %w", name, e)
		}
		return nil, out, fmt.Errorf("DocumentPropertiesW(%s): драйвер не вернул DEVMODE (size=%d)", name, size)
	}
	if size > 1<<20 {
		return nil, out, fmt.Errorf("DocumentPropertiesW(%s): слишком большой DEVMODE (%d байт)", name, size)
	}
	buf := make([]byte, size)
	raw, _, _ := procDocumentPropertiesW.Call(0, handle, uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&buf[0])), 0, dmOutBuffer)
	rc := int(int32(uint32(raw)))
	if rc <= 0 {
		return nil, out, fmt.Errorf("DocumentPropertiesW(%s) get: код %d", name, rc)
	}
	out = *(*devModeW)(unsafe.Pointer(&buf[0]))
	return buf, out, nil
}

func mergeWindowsDevMode(handle uintptr, name string, inDM []byte) ([]byte, error) {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	in := make([]byte, len(inDM))
	copy(in, inDM)
	out := make([]byte, len(inDM))
	raw, _, _ := procDocumentPropertiesW.Call(
		0,
		handle,
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(&out[0])),
		uintptr(unsafe.Pointer(&in[0])),
		dmInOutBuffer,
	)
	rc := int(int32(uint32(raw)))
	if rc <= 0 {
		return nil, fmt.Errorf("DocumentPropertiesW(%s) merge: код %d", name, rc)
	}
	return out, nil
}

func windowsPaperCode(id string) (int16, bool) {
	switch id {
	case "na_letter_8.5x11in":
		return 1, true
	case "na_legal_8.5x14in":
		return 5, true
	case "iso_a3_297x420mm":
		return 8, true
	case "iso_a4_210x297mm":
		return 9, true
	case "iso_a5_148x210mm":
		return 11, true
	case "jis_b5_182x257mm":
		return 13, true
	}
	if strings.HasPrefix(id, "win_paper_") {
		n, err := strconv.Atoi(strings.TrimPrefix(id, "win_paper_"))
		if err == nil && n > 0 && n <= 32767 {
			return int16(n), true
		}
	}
	return 0, false
}

func windowsQualityCode(id string) (int16, bool) {
	switch id {
	case "draft":
		return -1, true
	case "low":
		return -2, true
	case "medium":
		return -3, true
	case "high":
		return -4, true
	}
	if strings.HasPrefix(id, "dpi-") {
		n, err := strconv.Atoi(strings.TrimPrefix(id, "dpi-"))
		if err == nil && n > 0 && n <= 32767 {
			return int16(n), true
		}
	}
	return 0, false
}

func windowsBinCode(id string) (int16, bool) {
	if strings.HasPrefix(id, "win_bin_") {
		n, err := strconv.Atoi(strings.TrimPrefix(id, "win_bin_"))
		if err == nil && n > 0 && n <= 32767 {
			return int16(n), true
		}
	}
	return 0, false
}

func resolveWindowsOrientation(setting string, pageWidthDIP, pageHeightDIP float64) int16 {
	switch setting {
	case "portrait":
		return dmOrientPortrait
	case "landscape":
		return dmOrientLandscape
	}
	if pageWidthDIP > pageHeightDIP {
		return dmOrientLandscape
	}
	return dmOrientPortrait
}

func applyWindowsPrintSettings(dm *devModeW, s contracts.PrintSettings, orientation int16) error {
	paperCode, ok := windowsPaperCode(s.MediaSizeID)
	if !ok {
		return fmt.Errorf("Windows: неизвестный размер бумаги %q", s.MediaSizeID)
	}
	dm.PaperSize = paperCode
	dm.Fields |= dmPaperSize

	if orientation != dmOrientPortrait && orientation != dmOrientLandscape {
		orientation = dmOrientPortrait
	}
	dm.Orientation = orientation
	dm.Fields |= dmOrientation

	copies := s.Copies
	if copies < 1 {
		copies = 1
	}
	if copies > 32767 {
		return fmt.Errorf("Windows: слишком большое число копий %d", copies)
	}
	dm.Copies = int16(copies)
	dm.Fields |= dmCopies
	if copies > 1 {
		if s.Collate {
			dm.Collate = 1
		} else {
			dm.Collate = 0
		}
		dm.Fields |= dmCollate
	}

	switch s.Duplex {
	case "one-sided", "":
		dm.Duplex = dmDupSimplex
	case "two-sided-long-edge":
		dm.Duplex = dmDupVertical
	case "two-sided-short-edge":
		dm.Duplex = dmDupHorizontal
	default:
		return fmt.Errorf("Windows: неизвестный режим duplex %q", s.Duplex)
	}
	dm.Fields |= dmDuplex

	switch s.ColorMode {
	case "", "monochrome":
		dm.Color = dmColorMonochrome
	case "color":
		dm.Color = dmColorColor
	default:
		return fmt.Errorf("Windows: неизвестный цветовой режим %q", s.ColorMode)
	}
	dm.Fields |= dmColor

	if s.QualityID != nil && strings.TrimSpace(*s.QualityID) != "" {
		q, ok := windowsQualityCode(*s.QualityID)
		if !ok {
			return fmt.Errorf("Windows: неизвестное качество печати %q", *s.QualityID)
		}
		dm.PrintQuality = q
		dm.Fields |= dmPrintQuality
	}
	if s.InputTrayID != nil && strings.TrimSpace(*s.InputTrayID) != "" {
		bin, ok := windowsBinCode(*s.InputTrayID)
		if !ok {
			return fmt.Errorf("Windows: неизвестный лоток подачи %q", *s.InputTrayID)
		}
		dm.DefaultSource = bin
		dm.Fields |= dmDefaultSource
	}
	return nil
}

func createWindowsPrintDC(name string, devmode []byte) (uintptr, error) {
	devicePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	driverPtr, _ := syscall.UTF16PtrFromString("WINSPOOL")
	var dmPtr uintptr
	if len(devmode) > 0 {
		dmPtr = uintptr(unsafe.Pointer(&devmode[0]))
	}
	hdc, _, e := procCreateDCW.Call(
		uintptr(unsafe.Pointer(driverPtr)),
		uintptr(unsafe.Pointer(devicePtr)),
		0,
		dmPtr,
	)
	if hdc != 0 {
		return hdc, nil
	}
	// Some drivers prefer a NULL driver name for a local spooler queue.
	hdc2, _, e2 := procCreateDCW.Call(0, uintptr(unsafe.Pointer(devicePtr)), 0, dmPtr)
	if hdc2 != 0 {
		return hdc2, nil
	}
	if e2 != syscall.Errno(0) {
		e = e2
	}
	return 0, fmt.Errorf("Windows: CreateDCW(%s): %w", name, e)
}

func deleteWindowsDC(hdc uintptr) {
	if hdc != 0 {
		_, _, _ = procDeleteDC.Call(hdc)
	}
}

func winGetDeviceCaps(hdc uintptr, index uintptr) int {
	r, _, _ := procGetDeviceCaps.Call(hdc, index)
	return int(int32(uint32(r)))
}

func windowsRenderDPI(dpiX, dpiY int) int {
	dpi := dpiX
	if dpiY > dpi {
		dpi = dpiY
	}
	if dpi < 150 {
		dpi = 150
	}
	if dpi > 300 {
		dpi = 300
	}
	return dpi
}

func nUpCells(nup int, area printRect, landscape bool) []printRect {
	if nup < 1 {
		nup = 1
	}
	var cols, rows int
	switch nup {
	case 1:
		cols, rows = 1, 1
	case 2:
		if landscape {
			cols, rows = 2, 1
		} else {
			cols, rows = 1, 2
		}
	case 4:
		cols, rows = 2, 2
	case 6:
		if landscape {
			cols, rows = 3, 2
		} else {
			cols, rows = 2, 3
		}
	case 9:
		cols, rows = 3, 3
	default:
		cols = int(math.Ceil(math.Sqrt(float64(nup))))
		if cols < 1 {
			cols = 1
		}
		rows = (nup + cols - 1) / cols
	}
	cells := make([]printRect, 0, nup)
	for r := 0; r < rows; r++ {
		y0 := area.Y + area.H*r/rows
		y1 := area.Y + area.H*(r+1)/rows
		for c := 0; c < cols; c++ {
			x0 := area.X + area.W*c/cols
			x1 := area.X + area.W*(c+1)/cols
			cells = append(cells, printRect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0})
			if len(cells) == nup {
				return cells
			}
		}
	}
	return cells
}

func fitBitmapRect(srcW, srcH int, cell printRect) printRect {
	if srcW <= 0 || srcH <= 0 || cell.W <= 0 || cell.H <= 0 {
		return cell
	}
	scale := math.Min(float64(cell.W)/float64(srcW), float64(cell.H)/float64(srcH))
	tw := maxInt(1, int(math.Round(float64(srcW)*scale)))
	th := maxInt(1, int(math.Round(float64(srcH)*scale)))
	if tw > cell.W {
		tw = cell.W
	}
	if th > cell.H {
		th = cell.H
	}
	return printRect{
		X: cell.X + (cell.W-tw)/2,
		Y: cell.Y + (cell.H-th)/2,
		W: tw,
		H: th,
	}
}

func actualPageRect(pageWidthDIP, pageHeightDIP float64, dpiX, dpiY int, cell printRect) printRect {
	if pageWidthDIP <= 0 || pageHeightDIP <= 0 || cell.W <= 0 || cell.H <= 0 {
		return cell
	}
	tw := maxInt(1, int(math.Round(pageWidthDIP*float64(dpiX)/96.0)))
	th := maxInt(1, int(math.Round(pageHeightDIP*float64(dpiY)/96.0)))
	x := cell.X
	if tw <= cell.W {
		x = cell.X + (cell.W-tw)/2
	}
	y := cell.Y
	if th <= cell.H {
		y = cell.Y + (cell.H-th)/2
	}
	return printRect{X: x, Y: y, W: tw, H: th}
}

func placementRect(img *renderedBitmap, pageWidthDIP, pageHeightDIP float64, cell printRect, scaling string, dpiX, dpiY int) printRect {
	if scaling == "actual" {
		return actualPageRect(pageWidthDIP, pageHeightDIP, dpiX, dpiY, cell)
	}
	return fitBitmapRect(img.Width, img.Height, cell)
}

func stretchDIBits(hdc uintptr, img *renderedBitmap, dst printRect) error {
	if img == nil || img.Width <= 0 || img.Height <= 0 || len(img.Pixels) < img.Width*img.Height*4 {
		return errors.New("пустые растровые данные страницы")
	}
	if dst.W <= 0 || dst.H <= 0 {
		return errors.New("пустая область вывода страницы")
	}
	bi := bitmapInfo{Header: bitmapInfoHeader{
		Size:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width:       int32(img.Width),
		Height:      -int32(img.Height),
		Planes:      1,
		BitCount:    32,
		Compression: 0,
		SizeImage:   uint32(len(img.Pixels)),
	}}
	r, _, e := procStretchDIBits.Call(
		hdc,
		uintptr(dst.X),
		uintptr(dst.Y),
		uintptr(dst.W),
		uintptr(dst.H),
		0,
		0,
		uintptr(img.Width),
		uintptr(img.Height),
		uintptr(unsafe.Pointer(&img.Pixels[0])),
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColors,
		srcCopy,
	)
	if r == 0 || int32(uint32(r)) < 0 {
		return fmt.Errorf("StretchDIBits: %w", e)
	}
	return nil
}

func (a *WindowsAdapter) Submit(ctx context.Context, sub Submission) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(sub.PrinterSystemName) == "" {
		return "", errors.New("Windows: пустое имя очереди печати")
	}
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
	return submitWindowsPDF(ctx, sub.PrinterSystemName, sub.Title, prepared, validated)
}

func submitWindowsPDF(ctx context.Context, printerName, title, pdfPath string, s contracts.PrintSettings) (string, error) {
	cleanupCOM, err := enterWinRT()
	if err != nil {
		return "", fmt.Errorf("Windows: не удалось инициализировать WinRT: %w", err)
	}
	defer cleanupCOM()

	doc, err := openWinRTPDF(ctx, pdfPath)
	if err != nil {
		return "", fmt.Errorf("Windows: не удалось открыть PDF для печати: %w", err)
	}
	defer doc.close()
	pageCount := doc.pageCount
	if pageCount <= 0 {
		return "", errors.New("Windows: подготовленный PDF не содержит страниц")
	}
	firstW, firstH, err := doc.pageSize(0)
	if err != nil {
		return "", fmt.Errorf("Windows: не удалось прочитать размер первой страницы PDF: %w", err)
	}
	orientation := resolveWindowsOrientation(s.Orientation, firstW, firstH)

	handle, err := openWindowsPrinter(printerName)
	if err != nil {
		return "", err
	}
	defer closeWindowsPrinter(handle)

	dmBuf, baseDM, err := readWindowsDevModeBuffer(handle, printerName)
	if err != nil {
		return "", fmt.Errorf("Windows: не удалось прочитать DEVMODE драйвера: %w", err)
	}
	dm := baseDM
	if err := applyWindowsPrintSettings(&dm, s, orientation); err != nil {
		return "", err
	}
	*(*devModeW)(unsafe.Pointer(&dmBuf[0])) = dm
	merged, err := mergeWindowsDevMode(handle, printerName, dmBuf)
	if err != nil {
		return "", fmt.Errorf("Windows: драйвер не принял настройки печати: %w", err)
	}

	hdc, err := createWindowsPrintDC(printerName, merged)
	if err != nil {
		return "", err
	}
	defer deleteWindowsDC(hdc)
	defer runtime.KeepAlive(merged)

	horzRes := winGetDeviceCaps(hdc, capHorzRes)
	vertRes := winGetDeviceCaps(hdc, capVertRes)
	dpiX := winGetDeviceCaps(hdc, capLogPixelsX)
	dpiY := winGetDeviceCaps(hdc, capLogPixelsY)
	if horzRes <= 0 || vertRes <= 0 || dpiX <= 0 || dpiY <= 0 {
		return "", fmt.Errorf("Windows: драйвер вернул некорректные параметры печатной области (%dx%d, %dx%d dpi)", horzRes, vertRes, dpiX, dpiY)
	}

	title16, err := syscall.UTF16PtrFromString(safeTitle(title))
	if err != nil {
		return "", err
	}
	docInfo := docInfo1W{DocName: title16}
	jobRaw, _, startErr := procStartDocW.Call(hdc, uintptr(unsafe.Pointer(&docInfo)))
	runtime.KeepAlive(title16)
	jobID := int32(uint32(jobRaw))
	if jobID <= 0 {
		return "", fmt.Errorf("Windows: StartDocW не создал задание печати: %w", startErr)
	}
	jobStarted := true
	cancelPartial := func() {
		if !jobStarted {
			return
		}
		jobStarted = false
		_, _, _ = procAbortDoc.Call(hdc)
		cancelWindowsJobRaw(handle, uint32(jobID))
	}

	_, _, _ = procSetStretchBltMode.Call(hdc, halftoneMode)
	_, _, _ = procSetBrushOrgEx.Call(hdc, 0, 0, 0)

	pagesPerSheet := s.NUp
	if pagesPerSheet < 1 {
		pagesPerSheet = 1
	}
	printArea := printRect{X: 0, Y: 0, W: horzRes, H: vertRes}
	cells := nUpCells(pagesPerSheet, printArea, horzRes >= vertRes)
	renderDPI := windowsRenderDPI(dpiX, dpiY)

	for sheetStart := 0; sheetStart < pageCount; sheetStart += pagesPerSheet {
		if err := ctx.Err(); err != nil {
			cancelPartial()
			return "", err
		}
		if r, _, e := procStartPage.Call(hdc); int32(uint32(r)) <= 0 {
			cancelPartial()
			return "", fmt.Errorf("Windows: StartPage не удался: %w", e)
		}
		if r, _, e := procPatBlt.Call(hdc, 0, 0, uintptr(horzRes), uintptr(vertRes), whiteness); r == 0 {
			cancelPartial()
			return "", fmt.Errorf("Windows: не удалось очистить страницу: %w", e)
		}
		for k := 0; k < pagesPerSheet; k++ {
			pageIndex := sheetStart + k
			if pageIndex >= pageCount {
				break
			}
			if err := ctx.Err(); err != nil {
				cancelPartial()
				return "", err
			}
			img, err := doc.renderPage(ctx, pageIndex, renderDPI)
			if err != nil {
				cancelPartial()
				return "", fmt.Errorf("Windows: ошибка подготовки страницы %d: %w", pageIndex+1, err)
			}
			dst := placementRect(img, img.PageWidthDIP, img.PageHeightDIP, cells[k], s.Scaling, dpiX, dpiY)
			if err := stretchDIBits(hdc, img, dst); err != nil {
				cancelPartial()
				return "", fmt.Errorf("Windows: не удалось вывести страницу %d: %w", pageIndex+1, err)
			}
		}
		if r, _, e := procEndPage.Call(hdc); int32(uint32(r)) <= 0 {
			cancelPartial()
			return "", fmt.Errorf("Windows: EndPage не удался: %w", e)
		}
	}
	if r, _, e := procEndDoc.Call(hdc); int32(uint32(r)) <= 0 {
		cancelPartial()
		return "", fmt.Errorf("Windows: EndDoc не удался: %w", e)
	}
	jobStarted = false
	return strconv.FormatUint(uint64(uint32(jobID)), 10), nil
}

func parseWindowsJobID(osJobID string) (uint32, error) {
	s := strings.TrimSpace(osJobID)
	if s == "" {
		return 0, errors.New("Windows: пустой идентификатор задания")
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("Windows: некорректный идентификатор задания %q", osJobID)
	}
	return uint32(n), nil
}

func isWindowsJobNotFound(errno error) bool {
	if errno == nil {
		return false
	}
	return errno == winErrInvalidParameter || errno == winErrNotFound
}

func getWindowsJobInfo(handle uintptr, jobID uint32) (jobInfo1W, bool, string, error) {
	if handle == 0 {
		return jobInfo1W{}, false, "", errors.New("Windows: очередь печати не открыта")
	}
	var needed uint32
	r, _, e := procGetJobW.Call(handle, uintptr(jobID), jobInfoLevel1, 0, 0, uintptr(unsafe.Pointer(&needed)))
	if r == 0 && needed == 0 {
		if isWindowsJobNotFound(e) {
			return jobInfo1W{}, false, "", nil
		}
		if e == syscall.Errno(0) {
			return jobInfo1W{}, false, "", fmt.Errorf("GetJobW(%d): буфер задания не получен", jobID)
		}
		return jobInfo1W{}, false, "", fmt.Errorf("GetJobW(%d): %w", jobID, e)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if needed == 0 {
			needed = 4096
		}
		buf := make([]byte, int(needed)+256)
		var got uint32
		r, _, e = procGetJobW.Call(
			handle,
			uintptr(jobID),
			jobInfoLevel1,
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			uintptr(unsafe.Pointer(&got)),
		)
		if r != 0 {
			info := *(*jobInfo1W)(unsafe.Pointer(&buf[0]))
			msg := ""
			if info.StatusString != 0 {
				msg = utf16PtrToString((*uint16)(unsafe.Pointer(info.StatusString)))
			}
			return info, true, msg, nil
		}
		if e == winErrInsufficientBuffer && attempt == 0 {
			if got > needed {
				needed = got
			} else if needed < 1<<20 {
				needed *= 2
			}
			continue
		}
		if isWindowsJobNotFound(e) {
			return jobInfo1W{}, false, "", nil
		}
		return jobInfo1W{}, false, "", fmt.Errorf("GetJobW(%d): %w", jobID, e)
	}
	return jobInfo1W{}, false, "", fmt.Errorf("GetJobW(%d): не удалось получить буфер задания", jobID)
}

func windowsJobStatus(info jobInfo1W, statusMessage string) JobStatus {
	raw := map[string]any{
		"job_id":       info.JobID,
		"status":       info.Status,
		"total_pages":  info.TotalPages,
		"pages_printed": info.PagesPrinted,
	}
	if statusMessage != "" {
		raw["status_text"] = statusMessage
	}
	st := JobStatus{Raw: raw, Message: statusMessage}
	switch {
	case info.Status&jobStatusDeleted != 0:
		st.State = JobCancelled
	case info.Status&jobStatusError != 0:
		st.State = JobFailed
		if st.Message == "" {
			st.Message = "Спулер Windows сообщил об ошибке печати"
		}
	case info.Status&(jobStatusComplete|jobStatusPrinted|jobStatusRetained) != 0:
		st.State = JobCompleted
	case info.Status&jobStatusPrinting != 0:
		st.State = JobProcessing
	case info.PagesPrinted > 0 && (info.TotalPages == 0 || info.PagesPrinted < info.TotalPages):
		st.State = JobProcessing
	case info.Status&jobStatusSpooling != 0:
		st.State = JobQueued
	case info.Status&(jobStatusPaused|jobStatusOffline|jobStatusPaperOut|jobStatusUserIntervent|jobStatusBlockedDevQ|jobStatusRestart|jobStatusDeleting) != 0:
		st.State = JobProcessing
	case info.Status == 0:
		if info.TotalPages > 0 && info.PagesPrinted >= info.TotalPages {
			st.State = JobCompleted
		} else if info.PagesPrinted > 0 {
			st.State = JobProcessing
		} else {
			st.State = JobQueued
		}
	default:
		st.State = JobUnknown
	}
	return st
}

func (a *WindowsAdapter) GetJobStatus(ctx context.Context, systemName, osJobID string) (JobStatus, error) {
	if err := ctx.Err(); err != nil {
		return JobStatus{}, err
	}
	jobID, err := parseWindowsJobID(osJobID)
	if err != nil {
		return JobStatus{}, err
	}
	handle, err := openWindowsPrinter(systemName)
	if err != nil {
		return JobStatus{}, err
	}
	defer closeWindowsPrinter(handle)
	info, found, msg, err := getWindowsJobInfo(handle, jobID)
	if err != nil {
		return JobStatus{}, err
	}
	if !found {
		return JobStatus{
			State:   JobCompleted,
			Raw:     map[string]any{"job_id": jobID, "present": false},
			Message: "Задание отсутствует в очереди печати (обработано или удалено)",
		}, nil
	}
	return windowsJobStatus(info, msg), nil
}

func cancelWindowsJobRaw(handle uintptr, jobID uint32) bool {
	if handle == 0 || jobID == 0 {
		return false
	}
	r, _, _ := procSetJobW.Call(handle, uintptr(jobID), 0, 0, jobControlCancel)
	return r != 0
}

func (a *WindowsAdapter) Cancel(ctx context.Context, systemName, osJobID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	jobID, err := parseWindowsJobID(osJobID)
	if err != nil {
		return err
	}
	handle, err := openWindowsPrinterAccess(systemName, printerAllAccess)
	if err != nil {
		handle2, err2 := openWindowsPrinterAccess(systemName, printerUseAccess)
		if err2 != nil {
			return fmt.Errorf("Windows: не удалось открыть очередь для отмены задания: %w", err)
		}
		handle = handle2
	}
	defer closeWindowsPrinter(handle)

	info, found, _, err := getWindowsJobInfo(handle, jobID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("Windows: задание %d не найдено в очереди — отмена не подтверждена", jobID)
	}
	pre := windowsJobStatus(info, "")
	switch pre.State {
	case JobCancelled:
		return nil
	case JobCompleted, JobFailed:
		return fmt.Errorf("Windows: задание %d уже завершено, отмена невозможна", jobID)
	}

	r, _, e := procSetJobW.Call(handle, uintptr(jobID), 0, 0, jobControlCancel)
	if r == 0 {
		if e == syscall.Errno(0) {
			return fmt.Errorf("Windows: SetJobW не отменил задание %d", jobID)
		}
		return fmt.Errorf("Windows: SetJobW не отменил задание %d: %w", jobID, e)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		info2, found2, _, err2 := getWindowsJobInfo(handle, jobID)
		if err2 != nil {
			return fmt.Errorf("Windows: не удалось подтвердить отмену задания %d: %w", jobID, err2)
		}
		if !found2 {
			return nil
		}
		if info2.Status&jobStatusDeleted != 0 {
			return nil
		}
		if info2.Status&(jobStatusPrinted|jobStatusComplete) != 0 {
			return fmt.Errorf("Windows: задание %d уже завершилось до отмены", jobID)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Windows: спулер не подтвердил отмену задания %d", jobID)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
