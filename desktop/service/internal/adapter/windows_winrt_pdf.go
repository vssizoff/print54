//go:build windows

package adapter

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// This file contains a minimal, self-contained WinRT COM binding for
// Windows.Data.Pdf (Windows 10/11). It deliberately avoids CGO: the service is
// built with CGO_ENABLED=0. Only the few interfaces needed to load a PDF and
// render pages into an in-memory BMP stream are bound here.

var (
	combaseDLL                  = syscall.NewLazyDLL("combase.dll")
	procRoInitialize            = combaseDLL.NewProc("RoInitialize")
	procRoUninitialize          = combaseDLL.NewProc("RoUninitialize")
	procRoGetActivationFactory  = combaseDLL.NewProc("RoGetActivationFactory")
	procRoActivateInstance      = combaseDLL.NewProc("RoActivateInstance")
	procWindowsCreateString     = combaseDLL.NewProc("WindowsCreateString")
	procWindowsDeleteString     = combaseDLL.NewProc("WindowsDeleteString")
)

var (
	guidIStorageFileStatics        = parseWinGUID("5984c710-daf2-43c8-8bb4-a4d3eacfd03f")
	guidPdfDocument                = parseWinGUID("ac7ebedd-80fa-4089-846e-81b77ff5a86c")
	guidPdfDocumentStatics         = parseWinGUID("433a0b5f-c007-4788-90f2-08143d922599")
	guidPdfPage                    = parseWinGUID("9db4b0c8-5320-4cfc-ad76-493fdad0e594")
	guidPdfPageRenderOptions       = parseWinGUID("3c98056f-b7cf-4c29-9a04-52d90267f425")
	guidIRandomAccessStream        = parseWinGUID("905a0fe1-bc53-11df-8c49-001e4fc686da")
	guidIDataReader                = parseWinGUID("e2b50029-b4c1-4314-a4b8-fb813a2f275e")
	guidIDataReaderFactory         = parseWinGUID("d7527847-57da-4e15-914c-06806699a098")
	guidIClosable                  = parseWinGUID("30d5a829-7fa4-4026-83bb-d75bae4ea99e")
	guidIAsyncInfo                 = parseWinGUID("00000036-0000-0000-c000-000000000046")
	guidBitmapEncoderBMP           = parseWinGUID("69be8bb4-d66d-47c8-865a-ed1589433782")
)

// WinRT ABI vtable slots used here. Slots 0-2 are IUnknown and slots 3-5 are
// IInspectable, so the first interface-specific method is slot 6.
//
// IAsyncAction and IAsyncOperation<T> only expose put_Completed (6),
// get_Completed (7) and GetResults (8) in their own vtables. IAsyncInfo
// (get_Id=6, get_Status=7, get_ErrorCode=8, Cancel=9, Close=10) is a separate
// "requires" interface obtained with QueryInterface.
const (
	comSlotQueryInterface = 0
	comSlotRelease        = 2

	asyncSlotGetResults = 8

	asyncInfoSlotGetStatus    = 7
	asyncInfoSlotGetErrorCode = 8
	asyncInfoSlotCancel       = 9

	closableSlotClose = 6

	storageFileStaticsGetFileFromPathAsync = 6
	pdfDocumentStaticsLoadFromFileAsync    = 6
	pdfDocumentGetPage                     = 6
	pdfDocumentGetPageCount                = 7
	pdfPageRenderWithOptionsToStreamAsync  = 7
	pdfPageGetSize                         = 10
	pdfRenderOptsSetDestinationWidth       = 9
	pdfRenderOptsSetDestinationHeight      = 11
	pdfRenderOptsSetBackgroundColor        = 13
	pdfRenderOptsSetBitmapEncoderId        = 17
	randomAccessStreamGetSize              = 6
	randomAccessStreamGetInputStreamAt     = 8
	randomAccessStreamSeek                 = 11
	dataReaderFactoryCreateDataReader      = 6
	dataReaderReadBytes                    = 14
	dataReaderLoadAsync                    = 29
)

func parseWinGUID(s string) syscall.GUID {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		panic("invalid GUID literal: " + s)
	}
	hexVal := func(c byte) uint64 {
		switch {
		case c >= '0' && c <= '9':
			return uint64(c - '0')
		case c >= 'a' && c <= 'f':
			return uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			return uint64(c-'A') + 10
		}
		panic("invalid GUID literal: " + s)
	}
	parse := func(part string) uint64 {
		var v uint64
		for i := 0; i < len(part); i++ {
			v = (v << 4) | hexVal(part[i])
		}
		return v
	}
	var g syscall.GUID
	g.Data1 = uint32(parse(s[0:8]))
	g.Data2 = uint16(parse(s[9:13]))
	g.Data3 = uint16(parse(s[14:18]))
	g.Data4[0] = byte(parse(s[19:21]))
	g.Data4[1] = byte(parse(s[21:23]))
	for i := 0; i < 6; i++ {
		g.Data4[2+i] = byte(parse(s[24+i*2 : 26+i*2]))
	}
	return g
}

func hresultFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hresultText(hr uintptr) string { return fmt.Sprintf("0x%08X", uint32(hr)) }

func comCall(obj unsafe.Pointer, slot int, args ...uintptr) uintptr {
	if obj == nil {
		return 0x80004003 // E_POINTER
	}
	vtbl := *(*unsafe.Pointer)(obj)
	if vtbl == nil {
		return 0x80004003
	}
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(slot)*unsafe.Sizeof(uintptr(0))))
	if fn == 0 {
		return 0x80004003
	}
	callArgs := make([]uintptr, 0, len(args)+1)
	callArgs = append(callArgs, uintptr(obj))
	callArgs = append(callArgs, args...)
	r, _, _ := syscall.SyscallN(fn, callArgs...)
	return r
}

func comRelease(obj unsafe.Pointer) {
	if obj != nil {
		_ = comCall(obj, comSlotRelease)
	}
}

func comQueryInterface(obj unsafe.Pointer, iid syscall.GUID) (unsafe.Pointer, error) {
	var out unsafe.Pointer
	hr := comCall(obj, comSlotQueryInterface, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&out)))
	if hresultFailed(hr) || out == nil {
		return nil, fmt.Errorf("QueryInterface: %s", hresultText(hr))
	}
	return out, nil
}

func comClose(obj unsafe.Pointer) {
	if obj == nil {
		return
	}
	closable, err := comQueryInterface(obj, guidIClosable)
	if err != nil {
		return
	}
	defer comRelease(closable)
	_ = comCall(closable, closableSlotClose)
}

func newWinHString(s string) (uintptr, error) {
	u16, err := syscall.UTF16FromString(s)
	if err != nil {
		return 0, err
	}
	var h uintptr
	hr, _, _ := procWindowsCreateString.Call(
		uintptr(unsafe.Pointer(&u16[0])),
		uintptr(len(u16)-1),
		uintptr(unsafe.Pointer(&h)),
	)
	if hresultFailed(hr) {
		return 0, fmt.Errorf("WindowsCreateString: %s", hresultText(hr))
	}
	return h, nil
}

func deleteWinHString(h uintptr) {
	if h != 0 {
		_, _, _ = procWindowsDeleteString.Call(h)
	}
}

func winRTActivationFactory(class string, iid syscall.GUID) (unsafe.Pointer, error) {
	h, err := newWinHString(class)
	if err != nil {
		return nil, err
	}
	defer deleteWinHString(h)
	var out unsafe.Pointer
	hr, _, _ := procRoGetActivationFactory.Call(
		h,
		uintptr(unsafe.Pointer(&iid)),
		uintptr(unsafe.Pointer(&out)),
	)
	if hresultFailed(hr) || out == nil {
		return nil, fmt.Errorf("RoGetActivationFactory(%s): %s", class, hresultText(hr))
	}
	return out, nil
}

func winRTActivateInstance(class string) (unsafe.Pointer, error) {
	h, err := newWinHString(class)
	if err != nil {
		return nil, err
	}
	defer deleteWinHString(h)
	var out unsafe.Pointer
	hr, _, _ := procRoActivateInstance.Call(h, uintptr(unsafe.Pointer(&out)))
	if hresultFailed(hr) || out == nil {
		return nil, fmt.Errorf("RoActivateInstance(%s): %s", class, hresultText(hr))
	}
	return out, nil
}

// enterWinRT locks the current goroutine to an OS thread, initializes COM in
// MTA mode, and returns a cleanup function. All WinRT calls in one operation
// must run on the same goroutine/thread.
func enterWinRT() (func(), error) {
	runtime.LockOSThread()
	hr, _, _ := procRoInitialize.Call(1) // RO_INIT_MULTITHREADED
	initialized := false
	if hresultFailed(hr) {
		if uint32(hr) != 0x80010106 { // RPC_E_CHANGED_MODE
			runtime.UnlockOSThread()
			return nil, fmt.Errorf("RoInitialize: %s", hresultText(hr))
		}
		// The thread already belongs to a COM apartment; WinRT activation can
		// still be used, but we must not uninitialize it.
	} else {
		initialized = true
	}
	return func() {
		if initialized {
			_, _, _ = procRoUninitialize.Call()
		}
		runtime.UnlockOSThread()
	}, nil
}

func waitWinRT(ctx context.Context, obj unsafe.Pointer, timeout time.Duration, what string) error {
	info, err := comQueryInterface(obj, guidIAsyncInfo)
	if err != nil {
		return fmt.Errorf("%s: не удалось получить IAsyncInfo (%v)", what, err)
	}
	defer comRelease(info)
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			_ = comCall(info, asyncInfoSlotCancel)
			return err
		}
		var status int32
		hr := comCall(info, asyncInfoSlotGetStatus, uintptr(unsafe.Pointer(&status)))
		if hresultFailed(hr) {
			return fmt.Errorf("%s: не удалось получить статус WinRT (%s)", what, hresultText(hr))
		}
		switch status {
		case 0: // started
		case 1: // completed
			return nil
		case 2: // canceled
			return fmt.Errorf("%s: операция WinRT отменена", what)
		case 3: // error
			var code uint32
			hr2 := comCall(info, asyncInfoSlotGetErrorCode, uintptr(unsafe.Pointer(&code)))
			if hresultFailed(hr2) {
				return fmt.Errorf("%s: операция WinRT завершилась ошибкой", what)
			}
			return fmt.Errorf("%s: операция WinRT завершилась ошибкой 0x%08X", what, code)
		default:
			return fmt.Errorf("%s: неизвестный статус WinRT %d", what, status)
		}
		if time.Now().After(deadline) {
			_ = comCall(info, asyncInfoSlotCancel)
			return fmt.Errorf("%s: превышено время ожидания", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func winRTAsyncResultObject(obj unsafe.Pointer, what string) (unsafe.Pointer, error) {
	var out unsafe.Pointer
	hr := comCall(obj, asyncSlotGetResults, uintptr(unsafe.Pointer(&out)))
	if hresultFailed(hr) {
		return nil, fmt.Errorf("%s: не удалось получить результат WinRT (%s)", what, hresultText(hr))
	}
	if out == nil {
		return nil, fmt.Errorf("%s: WinRT вернул пустой результат", what)
	}
	return out, nil
}

func winRTAsyncActionResult(obj unsafe.Pointer, what string) error {
	hr := comCall(obj, asyncSlotGetResults)
	if hresultFailed(hr) {
		return fmt.Errorf("%s: не удалось получить результат WinRT (%s)", what, hresultText(hr))
	}
	return nil
}

type winrtSize struct {
	Width  float32
	Height float32
}

type renderedBitmap struct {
	Width        int
	Height       int
	Pixels       []byte // top-down BGRA rows, 4 bytes per pixel
	PageWidthDIP float64
	PageHeightDIP float64
}

type winrtPDFDocument struct {
	doc       unsafe.Pointer // IPdfDocument
	pageCount int
}

func openWinRTPDF(ctx context.Context, path string) (*winrtPDFDocument, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("не удалось определить путь к PDF: %w", err)
	}
	if st, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("PDF-файл недоступен: %w", err)
	} else if st.IsDir() {
		return nil, errors.New("PDF-файл недоступен: указан каталог")
	}

	fileFactory, err := winRTActivationFactory("Windows.Storage.StorageFile", guidIStorageFileStatics)
	if err != nil {
		return nil, err
	}
	defer comRelease(fileFactory)
	pathH, err := newWinHString(abs)
	if err != nil {
		return nil, err
	}
	defer deleteWinHString(pathH)

	var fileOp unsafe.Pointer
	hr := comCall(fileFactory, storageFileStaticsGetFileFromPathAsync, pathH, uintptr(unsafe.Pointer(&fileOp)))
	if hresultFailed(hr) || fileOp == nil {
		return nil, fmt.Errorf("Windows.Storage.StorageFile.GetFileFromPathAsync: %s", hresultText(hr))
	}
	if err := waitWinRT(ctx, fileOp, 20*time.Second, "открытие PDF-файла"); err != nil {
		comRelease(fileOp)
		return nil, err
	}
	file, err := winRTAsyncResultObject(fileOp, "открытие PDF-файла")
	comRelease(fileOp)
	if err != nil {
		return nil, err
	}
	defer comRelease(file)

	docFactory, err := winRTActivationFactory("Windows.Data.Pdf.PdfDocument", guidPdfDocumentStatics)
	if err != nil {
		return nil, err
	}
	defer comRelease(docFactory)

	var docOp unsafe.Pointer
	hr = comCall(docFactory, pdfDocumentStaticsLoadFromFileAsync, uintptr(file), uintptr(unsafe.Pointer(&docOp)))
	if hresultFailed(hr) || docOp == nil {
		return nil, fmt.Errorf("Windows.Data.Pdf.PdfDocument.LoadFromFileAsync: %s", hresultText(hr))
	}
	if err := waitWinRT(ctx, docOp, 30*time.Second, "загрузка PDF-документа"); err != nil {
		comRelease(docOp)
		return nil, err
	}
	rawDoc, err := winRTAsyncResultObject(docOp, "загрузка PDF-документа")
	comRelease(docOp)
	if err != nil {
		return nil, err
	}
	doc, err := comQueryInterface(rawDoc, guidPdfDocument)
	comRelease(rawDoc)
	if err != nil {
		return nil, err
	}

	var count uint32
	hr = comCall(doc, pdfDocumentGetPageCount, uintptr(unsafe.Pointer(&count)))
	if hresultFailed(hr) {
		comRelease(doc)
		return nil, fmt.Errorf("PdfDocument.PageCount: %s", hresultText(hr))
	}
	if count == 0 {
		comRelease(doc)
		return nil, errors.New("PDF-документ не содержит страниц")
	}
	return &winrtPDFDocument{doc: doc, pageCount: int(count)}, nil
}

func (d *winrtPDFDocument) close() {
	if d != nil && d.doc != nil {
		comClose(d.doc)
		comRelease(d.doc)
		d.doc = nil
	}
}

func (d *winrtPDFDocument) getPage(index int) (unsafe.Pointer, error) {
	var raw unsafe.Pointer
	hr := comCall(d.doc, pdfDocumentGetPage, uintptr(uint32(index)), uintptr(unsafe.Pointer(&raw)))
	if hresultFailed(hr) || raw == nil {
		return nil, fmt.Errorf("PdfDocument.GetPage(%d): %s", index, hresultText(hr))
	}
	page, err := comQueryInterface(raw, guidPdfPage)
	comRelease(raw)
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (d *winrtPDFDocument) pageSize(index int) (widthDIP, heightDIP float64, err error) {
	page, err := d.getPage(index)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		comClose(page)
		comRelease(page)
	}()
	var sz winrtSize
	hr := comCall(page, pdfPageGetSize, uintptr(unsafe.Pointer(&sz)))
	if hresultFailed(hr) {
		return 0, 0, fmt.Errorf("PdfPage.Size: %s", hresultText(hr))
	}
	w, h := float64(sz.Width), float64(sz.Height)
	if w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("PdfPage.Size: некорректный размер страницы %.2fx%.2f", w, h)
	}
	return w, h, nil
}

func (d *winrtPDFDocument) renderPage(ctx context.Context, index, renderDPI int) (*renderedBitmap, error) {
	page, err := d.getPage(index)
	if err != nil {
		return nil, err
	}
	defer func() {
		comClose(page)
		comRelease(page)
	}()

	var sz winrtSize
	hr := comCall(page, pdfPageGetSize, uintptr(unsafe.Pointer(&sz)))
	if hresultFailed(hr) {
		return nil, fmt.Errorf("PdfPage.Size: %s", hresultText(hr))
	}
	wDIP, hDIP := float64(sz.Width), float64(sz.Height)
	if wDIP <= 0 || hDIP <= 0 {
		return nil, fmt.Errorf("PdfPage.Size: некорректный размер страницы %.2fx%.2f", wDIP, hDIP)
	}
	if renderDPI < 72 {
		renderDPI = 72
	}
	scale := float64(renderDPI) / 96.0
	destW := int(math.Round(wDIP * scale))
	destH := int(math.Round(hDIP * scale))
	if destW < 1 {
		destW = 1
	}
	if destH < 1 {
		destH = 1
	}
	const (
		maxDim    = 6000
		maxPixels = 30_000_000
	)
	if destW > maxDim || destH > maxDim || destW*destH > maxPixels {
		ratio := 1.0
		if destW > maxDim {
			ratio = math.Min(ratio, float64(maxDim)/float64(destW))
		}
		if destH > maxDim {
			ratio = math.Min(ratio, float64(maxDim)/float64(destH))
		}
		if destW*destH > maxPixels {
			ratio = math.Min(ratio, math.Sqrt(float64(maxPixels)/float64(destW*destH)))
		}
		destW = maxInt(1, int(math.Floor(float64(destW)*ratio)))
		destH = maxInt(1, int(math.Floor(float64(destH)*ratio)))
	}

	streamRaw, err := winRTActivateInstance("Windows.Storage.Streams.InMemoryRandomAccessStream")
	if err != nil {
		return nil, err
	}
	defer comRelease(streamRaw)
	stream, err := comQueryInterface(streamRaw, guidIRandomAccessStream)
	if err != nil {
		return nil, err
	}
	defer comRelease(stream)

	optsRaw, err := winRTActivateInstance("Windows.Data.Pdf.PdfPageRenderOptions")
	if err != nil {
		return nil, err
	}
	defer comRelease(optsRaw)
	opts, err := comQueryInterface(optsRaw, guidPdfPageRenderOptions)
	if err != nil {
		return nil, err
	}
	defer comRelease(opts)

	// Windows.UI.Color is a 4-byte struct (A,R,G,B) passed by value in the
	// ABI; passing a pointer here would turn the stack address into the page
	// background color (dark/black output).
	white := uint32(0xFFFFFFFF)
	if hr := comCall(opts, pdfRenderOptsSetBackgroundColor, uintptr(white)); hresultFailed(hr) {
		return nil, fmt.Errorf("PdfPageRenderOptions.BackgroundColor: %s", hresultText(hr))
	}
	if hr := comCall(opts, pdfRenderOptsSetDestinationWidth, uintptr(destW)); hresultFailed(hr) {
		return nil, fmt.Errorf("PdfPageRenderOptions.DestinationWidth: %s", hresultText(hr))
	}
	if hr := comCall(opts, pdfRenderOptsSetDestinationHeight, uintptr(destH)); hresultFailed(hr) {
		return nil, fmt.Errorf("PdfPageRenderOptions.DestinationHeight: %s", hresultText(hr))
	}
	bmpEnc := guidBitmapEncoderBMP
	if hr := comCall(opts, pdfRenderOptsSetBitmapEncoderId, uintptr(unsafe.Pointer(&bmpEnc))); hresultFailed(hr) {
		return nil, fmt.Errorf("PdfPageRenderOptions.BitmapEncoderId: %s", hresultText(hr))
	}

	var action unsafe.Pointer
	hr = comCall(page, pdfPageRenderWithOptionsToStreamAsync, uintptr(stream), uintptr(opts), uintptr(unsafe.Pointer(&action)))
	if hresultFailed(hr) || action == nil {
		return nil, fmt.Errorf("PdfPage.RenderWithOptionsToStreamAsync: %s", hresultText(hr))
	}
	if err := waitWinRT(ctx, action, 60*time.Second, "рендеринг PDF-страницы"); err != nil {
		comRelease(action)
		return nil, err
	}
	if err := winRTAsyncActionResult(action, "рендеринг PDF-страницы"); err != nil {
		comRelease(action)
		return nil, err
	}
	comRelease(action)

	data, err := readWinRTRandomAccessStream(ctx, stream)
	if err != nil {
		return nil, err
	}
	bmp, err := parseWinBMP(data)
	if err != nil {
		return nil, err
	}
	bmp.PageWidthDIP = wDIP
	bmp.PageHeightDIP = hDIP
	return bmp, nil
}

func readWinRTRandomAccessStream(ctx context.Context, stream unsafe.Pointer) ([]byte, error) {
	if hr := comCall(stream, randomAccessStreamSeek, 0); hresultFailed(hr) {
		return nil, fmt.Errorf("IRandomAccessStream.Seek: %s", hresultText(hr))
	}
	var size uint64
	if hr := comCall(stream, randomAccessStreamGetSize, uintptr(unsafe.Pointer(&size))); hresultFailed(hr) {
		return nil, fmt.Errorf("IRandomAccessStream.Size: %s", hresultText(hr))
	}
	const maxStreamBytes = 256 << 20
	if size == 0 {
		return nil, errors.New("рендеринг PDF вернул пустой поток")
	}
	if size > maxStreamBytes {
		return nil, fmt.Errorf("рендеринг PDF вернул слишком большой поток (%d байт)", size)
	}
	var inputStream unsafe.Pointer
	hr := comCall(stream, randomAccessStreamGetInputStreamAt, 0, uintptr(unsafe.Pointer(&inputStream)))
	if hresultFailed(hr) || inputStream == nil {
		return nil, fmt.Errorf("IRandomAccessStream.GetInputStreamAt: %s", hresultText(hr))
	}
	defer comRelease(inputStream)

	readerFactory, err := winRTActivationFactory("Windows.Storage.Streams.DataReader", guidIDataReaderFactory)
	if err != nil {
		return nil, err
	}
	defer comRelease(readerFactory)
	var readerRaw unsafe.Pointer
	hr = comCall(readerFactory, dataReaderFactoryCreateDataReader, uintptr(inputStream), uintptr(unsafe.Pointer(&readerRaw)))
	if hresultFailed(hr) || readerRaw == nil {
		return nil, fmt.Errorf("DataReader.CreateDataReader: %s", hresultText(hr))
	}
	defer comRelease(readerRaw)
	reader, err := comQueryInterface(readerRaw, guidIDataReader)
	if err != nil {
		return nil, err
	}
	defer comRelease(reader)

	var loadOp unsafe.Pointer
	hr = comCall(reader, dataReaderLoadAsync, uintptr(uint32(size)), uintptr(unsafe.Pointer(&loadOp)))
	if hresultFailed(hr) || loadOp == nil {
		return nil, fmt.Errorf("DataReader.LoadAsync: %s", hresultText(hr))
	}
	if err := waitWinRT(ctx, loadOp, 20*time.Second, "чтение отрендеренной страницы"); err != nil {
		comRelease(loadOp)
		return nil, err
	}
	var loaded uint32
	hr = comCall(loadOp, asyncSlotGetResults, uintptr(unsafe.Pointer(&loaded)))
	comRelease(loadOp)
	if hresultFailed(hr) {
		return nil, fmt.Errorf("DataReader.LoadAsync: %s", hresultText(hr))
	}
	if loaded == 0 {
		return nil, errors.New("DataReader вернул 0 байт")
	}
	if uint64(loaded) > size {
		return nil, fmt.Errorf("DataReader вернул больше данных, чем есть в потоке (%d > %d)", loaded, size)
	}
	data := make([]byte, loaded)
	hr = comCall(reader, dataReaderReadBytes, uintptr(loaded), uintptr(unsafe.Pointer(&data[0])))
	if hresultFailed(hr) {
		return nil, fmt.Errorf("DataReader.ReadBytes: %s", hresultText(hr))
	}
	return data, nil
}

// parseWinBMP decodes the uncompressed BMP produced by WIC into top-down BGRA
// pixels suitable for StretchDIBits.
func parseWinBMP(data []byte) (*renderedBitmap, error) {
	if len(data) < 54 || data[0] != 'B' || data[1] != 'M' {
		return nil, errors.New("WinRT вернул поток не в формате BMP")
	}
	offBits := int(binary.LittleEndian.Uint32(data[10:14]))
	dibSize := int(binary.LittleEndian.Uint32(data[14:18]))
	if dibSize < 40 {
		return nil, fmt.Errorf("неподдерживаемый BMP-заголовок (%d байт)", dibSize)
	}
	width := int(int32(binary.LittleEndian.Uint32(data[18:22])))
	heightRaw := int(int32(binary.LittleEndian.Uint32(data[22:26])))
	bpp := int(binary.LittleEndian.Uint16(data[28:30]))
	compression := binary.LittleEndian.Uint32(data[30:34])
	if width <= 0 || heightRaw == 0 || width > 20000 || heightRaw > 20000 || heightRaw < -20000 {
		return nil, fmt.Errorf("некорректные размеры BMP %dx%d", width, heightRaw)
	}
	topDown := heightRaw < 0
	height := heightRaw
	if topDown {
		height = -height
	}
	if bpp != 24 && bpp != 32 {
		return nil, fmt.Errorf("неподдерживаемая глубина BMP %d бит", bpp)
	}
	if compression != 0 {
		if !(compression == 3 && bpp == 32 && len(data) >= 54+12) {
			return nil, fmt.Errorf("неподдерживаемое сжатие BMP %d", compression)
		}
		// BI_BITFIELDS: accept the canonical BGRA masks emitted by WIC.
		rMask := binary.LittleEndian.Uint32(data[54:58])
		gMask := binary.LittleEndian.Uint32(data[58:62])
		bMask := binary.LittleEndian.Uint32(data[62:66])
		if rMask != 0x00FF0000 || gMask != 0x0000FF00 || bMask != 0x000000FF {
			return nil, fmt.Errorf("неподдерживаемые цветовые маски BMP (%08X/%08X/%08X)", rMask, gMask, bMask)
		}
	}
	stride := ((width*bpp + 31) / 32) * 4
	if offBits < 54 || offBits > len(data) || stride <= 0 || height > (len(data)-offBits)/stride {
		return nil, errors.New("BMP-поток повреждён или обрезан")
	}
	pixels := make([]byte, width*height*4)
	for y := 0; y < height; y++ {
		srcY := y
		if !topDown {
			srcY = height - 1 - y
		}
		row := data[offBits+srcY*stride : offBits+(srcY+1)*stride]
		dst := pixels[y*width*4 : (y+1)*width*4]
		if bpp == 24 {
			for x := 0; x < width; x++ {
				dst[x*4] = row[x*3]
				dst[x*4+1] = row[x*3+1]
				dst[x*4+2] = row[x*3+2]
				dst[x*4+3] = 0xFF
			}
		} else {
			copy(dst, row[:width*4])
			for x := 0; x < width; x++ {
				dst[x*4+3] = 0xFF
			}
		}
	}
	return &renderedBitmap{Width: width, Height: height, Pixels: pixels}, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
