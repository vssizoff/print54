package contracts

import "testing"

func TestCapabilitiesUsable(t *testing.T) {
	caps := testCaps()
	caps.SchemaVersion = CapabilitiesSchemaVersion
	if !caps.Usable() {
		t.Fatalf("complete capability snapshot must be usable")
	}

	zero := PrinterCapabilities{}
	if zero.Usable() {
		t.Fatalf("zero capability snapshot must not be usable")
	}
	zero.SchemaVersion = CapabilitiesSchemaVersion
	zero.Adapter = "windows-spooler"
	if zero.Usable() {
		t.Fatalf("snapshot without standard options must not be usable")
	}

	cases := []struct {
		name   string
		mutate func(*PrinterCapabilities)
	}{
		{"schema", func(c *PrinterCapabilities) { c.SchemaVersion = 0 }},
		{"adapter", func(c *PrinterCapabilities) { c.Adapter = "  " }},
		{"media", func(c *PrinterCapabilities) { c.Standard.MediaSizes = nil }},
		{"duplex", func(c *PrinterCapabilities) { c.Standard.DuplexModes = nil }},
		{"color", func(c *PrinterCapabilities) { c.Standard.ColorModes = nil }},
	}
	for _, tc := range cases {
		c := caps
		tc.mutate(&c)
		if c.Usable() {
			t.Fatalf("case %s: snapshot must not be usable", tc.name)
		}
	}
}
