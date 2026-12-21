package convert

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"math"

	"github.com/go-pdf/fpdf"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// imagesToPDF places each decoded image on its own A4 page (orientation
// selected from the image), applying EXIF orientation and preserving aspect ratio.
func (s *Service) imagesToPDF(files [][]byte) ([]byte, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: нет изображений", ErrUnsupported)
	}
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetMargins(0, 0, 0)
	pdf.SetAutoPageBreak(false, 0)
	pdf.SetCompression(true)
	const margin = 5.0
	for i, raw := range files {
		img, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("%w: изображение %d не декодируется: %v", ErrUnsupported, i+1, err)
		}
		orientation := detectEXIFOrientation(raw)
		img = applyOrientation(img, orientation)
		bounds := img.Bounds()
		wpx, hpx := bounds.Dx(), bounds.Dy()
		if wpx <= 0 || hpx <= 0 {
			return nil, fmt.Errorf("%w: пустое изображение", ErrUnsupported)
		}
		// Flatten alpha onto white and encode JPEG for fpdf.
		jpg, err := encodeImageJPEG(img)
		if err != nil {
			return nil, err
		}
		name := fmt.Sprintf("img%d", i)
		info := pdf.RegisterImageOptionsReader(name, fpdf.ImageOptions{ImageType: "JPG"}, bytes.NewReader(jpg))
		if info == nil || pdf.Err() {
			return nil, fmt.Errorf("%w: не удалось добавить изображение в PDF", ErrConversionFailed)
		}
		orient := "P"
		pageW, pageH := 210.0, 297.0
		if wpx > hpx {
			orient = "L"
			pageW, pageH = 297.0, 210.0
		}
		pdf.AddPageFormat(orient, fpdf.SizeType{Wd: pageW, Ht: pageH})
		availW, availH := pageW-2*margin, pageH-2*margin
		scale := math.Min(availW/float64(wpx), availH/float64(hpx))
		dw, dh := float64(wpx)*scale, float64(hpx)*scale
		x := (pageW - dw) / 2
		y := (pageH - dh) / 2
		pdf.ImageOptions(name, x, y, dw, dh, false, fpdf.ImageOptions{ImageType: "JPG"}, 0, "")
		if pdf.Err() {
			return nil, fmt.Errorf("%w: %v", ErrConversionFailed, pdf.Error())
		}
	}
	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConversionFailed, err)
	}
	return buf.Bytes(), nil
}

func encodeImageJPEG(img image.Image) ([]byte, error) {
	b := img.Bounds()
	rgba := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	// white background
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			rgba.Set(x, y, color.White)
		}
	}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			a := float64(c.A) / 255.0
			rgba.Set(x-b.Min.X, y-b.Min.Y, color.RGBA{
				R: uint8(float64(c.R)*a + 255*(1-a)),
				G: uint8(float64(c.G)*a + 255*(1-a)),
				B: uint8(float64(c.B)*a + 255*(1-a)),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, rgba, &jpeg.Options{Quality: 90}); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConversionFailed, err)
	}
	return buf.Bytes(), nil
}

// detectEXIFOrientation extracts the EXIF/TIFF orientation tag (1..8) from
// JPEG (APP1), WebP (EXIF chunk) and TIFF bytes. Returns 1 when absent.
func detectEXIFOrientation(data []byte) int {
	if len(data) >= 4 && (bytes.Equal(data[:4], []byte{'I', 'I', 0x2A, 0x00}) || bytes.Equal(data[:4], []byte{'M', 'M', 0x00, 0x2A})) {
		if o := tiffOrientation(data); o != 0 {
			return o
		}
		return 1
	}
	if len(data) >= 4 && string(data[:4]) == "RIFF" && len(data) >= 12 && string(data[8:12]) == "WEBP" {
		pos := 12
		for pos+8 <= len(data) {
			id := string(data[pos : pos+4])
			size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
			start := pos + 8
			end := start + size
			if end > len(data) {
				break
			}
			if id == "EXIF" {
				chunk := data[start:end]
				if bytes.HasPrefix(chunk, []byte("Exif\x00\x00")) {
					chunk = chunk[6:]
				}
				if o := tiffOrientation(chunk); o != 0 {
					return o
				}
			}
			pos = end + (size & 1)
		}
		return 1
	}
	// JPEG
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			break
		}
		marker := data[pos+1]
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			pos += 2
			continue
		}
		if marker == 0xD9 || marker == 0xDA {
			break
		}
		seglen := int(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		if seglen < 2 || pos+2+seglen > len(data) {
			break
		}
		seg := data[pos+4 : pos+2+seglen]
		if marker == 0xE1 && bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
			if o := tiffOrientation(seg[6:]); o != 0 {
				return o
			}
		}
		pos += 2 + seglen
	}
	return 1
}

func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 0
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 0
	}
	if bo.Uint16(t[2:4]) != 42 {
		return 0
	}
	ifd := int(bo.Uint32(t[4:8]))
	if ifd < 0 || ifd+2 > len(t) {
		return 0
	}
	n := int(bo.Uint16(t[ifd : ifd+2]))
	for i := 0; i < n; i++ {
		off := ifd + 2 + i*12
		if off+12 > len(t) {
			break
		}
		tag := bo.Uint16(t[off : off+2])
		if tag == 0x0112 {
			typ := bo.Uint16(t[off+2 : off+4])
			count := bo.Uint32(t[off+4 : off+8])
			if typ == 3 && count >= 1 {
				o := int(bo.Uint16(t[off+8 : off+10]))
				if o >= 1 && o <= 8 {
					return o
				}
			}
		}
	}
	return 0
}

func applyOrientation(src image.Image, orientation int) image.Image {
	if orientation <= 1 || orientation > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	newW, newH := w, h
	if orientation >= 5 {
		newW, newH = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var nx, ny int
			switch orientation {
			case 2: // flip horizontal
				nx, ny = w-1-x, y
			case 3: // rotate 180
				nx, ny = w-1-x, h-1-y
			case 4: // flip vertical
				nx, ny = x, h-1-y
			case 5: // transpose
				nx, ny = y, x
			case 6: // rotate 90 CW
				nx, ny = h-1-y, x
			case 7: // transverse
				nx, ny = h-1-y, w-1-x
			case 8: // rotate 90 CCW
				nx, ny = y, w-1-x
			}
			dst.Set(nx, ny, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}
