//go:build windows

package adapter

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"printsystem/contracts"
)

// WindowsAdapter is a compile-verified scaffold for Windows. It enumerates
// locally installed queues through winspool.drv, but PDF print submission and
// driver capability extraction (PrintCapabilities/PrintTicket/DEVMODE) were
// NOT runtime-verified on Windows 10/11 in this environment. They return an
// explicit error instead of pretending to support printing. See
// docs/TECHNICAL_SPIKES.md. No network discovery is performed.
type WindowsAdapter struct{}

func NewWindows() *WindowsAdapter { return &WindowsAdapter{} }

func NewPlatform() PrinterAdapter { return NewWindows() }

func (a *WindowsAdapter) Name() string { return "windows-spooler-unverified" }

var (
	winspool          = syscall.NewLazyDLL("winspool.drv")
	procEnumPrintersW = winspool.NewProc("EnumPrintersW")
	procOpenPrinterW  = winspool.NewProc("OpenPrinterW")
	procClosePrinter  = winspool.NewProc("ClosePrinter")
	procGetPrinterW   = winspool.NewProc("GetPrinterW")
)

const (
	printerEnumLocal       = 0x00000002
	printerEnumConnections = 0x00000004
	printerAccessQuery     = 0x00000008
	printerInfoLevel2      = 2
)

type printerInfo2 struct {
	ServerName  *uint16
	PrinterName *uint16
	ShareName   *uint16
	PortName    *uint16
	DriverName  *uint16
	Comment     *uint16
	Location    *uint16
	DevMode     unsafe.Pointer
	SepFile     *uint16
	PrintProc   *uint16
	Datatype    *uint16
	Parameters  *uint16
	Attributes  uint32
	Priority    uint32
	DefaultPrio uint32
	StartTime   uint32
	UntilTime   uint32
	Status      uint32
	Jobs        uint32
	AveragePPM  uint32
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

func enumLocalPrinters() ([]printerInfo2, error) {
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
		out := make([]printerInfo2, 0, returned)
		base := uintptr(unsafe.Pointer(&buf[0]))
		size := unsafe.Sizeof(printerInfo2{})
		for i := uint32(0); i < returned; i++ {
			p := (*printerInfo2)(unsafe.Pointer(base + uintptr(i)*size))
			out = append(out, *p)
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
		name := utf16PtrToString(it.PrinterName)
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

func (a *WindowsAdapter) GetCapabilities(ctx context.Context, systemName string) (contracts.PrinterCapabilities, error) {
	return contracts.PrinterCapabilities{}, fmt.Errorf("Windows: получение PrintCapabilities/DEVMODE ещё не подтверждено spike на Windows 10/11 (см. docs/TECHNICAL_SPIKES.md)")
}

func (a *WindowsAdapter) GetPrinterStatus(ctx context.Context, systemName string) (contracts.PrinterState, error) {
	items, err := enumLocalPrinters()
	if err != nil {
		return contracts.PrinterUnknown, err
	}
	for _, it := range items {
		if utf16PtrToString(it.PrinterName) == systemName {
			return windowsState(it.Status, it.Attributes), nil
		}
	}
	return contracts.PrinterUnknown, fmt.Errorf("очередь не найдена: %s", systemName)
}

func (a *WindowsAdapter) Submit(ctx context.Context, sub Submission) (string, error) {
	return "", fmt.Errorf("Windows: PDF-конвейер печати не подтверждён spike на Windows 10/11 (см. docs/TECHNICAL_SPIKES.md); печать недоступна")
}

func (a *WindowsAdapter) GetJobStatus(ctx context.Context, systemName, osJobID string) (JobStatus, error) {
	return JobStatus{State: JobUnknown, Message: "Windows adapter не подтверждён"}, nil
}

func (a *WindowsAdapter) Cancel(ctx context.Context, systemName, osJobID string) error {
	return fmt.Errorf("Windows: отмена задания не подтверждена spike")
}

var _ = binary.LittleEndian
var _ = printerAccessQuery
var _ = printerInfoLevel2
var _ = procOpenPrinterW
var _ = procClosePrinter
var _ = procGetPrinterW
