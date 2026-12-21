//go:build !windows

package adapter

// NewPlatform returns the adapter for installed OS print queues on this
// platform. Linux uses the local CUPS daemon only; no network discovery is
// performed.
func NewPlatform() PrinterAdapter { return NewCUPS() }
