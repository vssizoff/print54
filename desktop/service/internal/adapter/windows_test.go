//go:build windows

package adapter

import (
	"testing"
	"unsafe"
)

// TestPrinterInfo2Layout guards the PRINTER_INFO_2W field order against the
// missing pSecurityDescriptor regression. A mismatch shifts every following
// pointer and array stride and crashes EnumPrintersW decoding.
func TestPrinterInfo2Layout(t *testing.T) {
	ptr := unsafe.Sizeof(uintptr(0))
	if got, want := unsafe.Offsetof(printerInfo2{}.SecurityDescriptor), 12*ptr; got != want {
		t.Fatalf("SecurityDescriptor offset = %d, want %d", got, want)
	}
	if got, want := unsafe.Offsetof(printerInfo2{}.Attributes), 13*ptr; got != want {
		t.Fatalf("Attributes offset = %d, want %d", got, want)
	}
	if got, want := unsafe.Sizeof(printerInfo2{}), 13*ptr+8*4; got != uintptr(want) {
		t.Fatalf("printerInfo2 size = %d, want %d", got, want)
	}
}
