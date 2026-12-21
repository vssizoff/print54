// Package assets embeds runtime converter resources.
package assets

import _ "embed"

//go:embed fonts/DejaVuSans.ttf
var DejaVuSansTTF []byte
