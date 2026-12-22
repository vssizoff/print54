//go:build windows

package adapter

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// TestWindowsLiveCapabilities is a read-only manual diagnostic for local
// Windows queues. It never submits print jobs and is opt-in.
func TestWindowsLiveCapabilities(t *testing.T) {
	if os.Getenv("PRINT54_WINDOWS_LIVE_TEST") != "1" {
		t.Skip("set PRINT54_WINDOWS_LIVE_TEST=1 to query local Windows printer capabilities")
	}
	a := NewWindows()
	infos, err := a.ListPrinters(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range infos {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		caps, err := a.GetCapabilities(ctx, info.SystemName)
		cancel()
		if err != nil {
			t.Logf("PRINTER %q ERROR: %v", info.SystemName, err)
			continue
		}
		b, _ := json.MarshalIndent(caps, "", "  ")
		t.Logf("PRINTER %q CAPS: %s", info.SystemName, string(b))
	}
}
