package mcpserver

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
)

const (
	// MaxMCPImagePreviewBytes bounds inline MCP ImageContent payloads so large
	// phone receipt photographs never time out hosted assistants.
	MaxMCPImagePreviewBytes = 512 << 10
	// MaxMCPImageEdge caps the longest dimension of generated inline previews.
	MaxMCPImageEdge = 1600
	// MaxMCPImageDecodeDimension and MaxMCPImageDecodePixels guard against
	// compressed image bombs before calling image.Decode.
	MaxMCPImageDecodeDimension = 12000
	MaxMCPImageDecodePixels    = 48_000_000
)

// isDecodableImageMIME reports MIME types handled by Go's stdlib image decoders.
func isDecodableImageMIME(mimeType string) bool {
	return mimeType == "image/jpeg" || mimeType == "image/png"
}

// buildBoundedImagePreview returns an inline-safe image payload for MCP ImageContent
// without modifying original stored bytes on disk. Small images within bounds are
// returned verbatim; larger images are downscaled and JPEG-encoded to stay <= MaxMCPImagePreviewBytes.
func buildBoundedImagePreview(raw []byte, mimeType string) (out []byte, outMime string, isPreview bool, width, height int, err error) {
	if !isDecodableImageMIME(mimeType) {
		return raw, mimeType, false, 0, 0, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, "", false, 0, 0, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > MaxMCPImageDecodeDimension || cfg.Height > MaxMCPImageDecodeDimension || int64(cfg.Width)*int64(cfg.Height) > MaxMCPImageDecodePixels {
		return nil, "", false, 0, 0, fmt.Errorf("image dimensions %dx%d exceed safe decode limit (%dpx max edge, %d max pixels)", cfg.Width, cfg.Height, MaxMCPImageDecodeDimension, MaxMCPImageDecodePixels)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", false, 0, 0, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	maxEdge := w
	if h > maxEdge {
		maxEdge = h
	}
	if len(raw) <= MaxMCPImagePreviewBytes && maxEdge <= MaxMCPImageEdge {
		return raw, mimeType, false, w, h, nil
	}

	curEdge := MaxMCPImageEdge
	if maxEdge < curEdge {
		curEdge = maxEdge
	}
	for attempt := 0; attempt < 5; attempt++ {
		dstW, dstH := fitWithin(w, h, curEdge)
		scaled := resizeBilinear(img, dstW, dstH)
		for _, q := range []int{82, 70, 58, 45} {
			var buf bytes.Buffer
			if encErr := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: q}); encErr != nil {
				return nil, "", false, 0, 0, encErr
			}
			if buf.Len() <= MaxMCPImagePreviewBytes {
				return buf.Bytes(), "image/jpeg", true, dstW, dstH, nil
			}
		}
		curEdge = int(float64(curEdge) * 0.72)
		if curEdge < 320 {
			curEdge = 320
		}
	}
	dstW, dstH := fitWithin(w, h, 320)
	scaled := resizeBilinear(img, dstW, dstH)
	var buf bytes.Buffer
	if encErr := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: 40}); encErr != nil {
		return nil, "", false, 0, 0, encErr
	}
	return buf.Bytes(), "image/jpeg", true, dstW, dstH, nil
}

func fitWithin(w, h, maxEdge int) (int, int) {
	if w <= maxEdge && h <= maxEdge {
		return w, h
	}
	if w >= h {
		nh := (h*maxEdge + w/2) / w
		if nh < 1 {
			nh = 1
		}
		return maxEdge, nh
	}
	nw := (w*maxEdge + h/2) / h
	if nw < 1 {
		nw = 1
	}
	return nw, maxEdge
}

// resizeBilinear performs a clean stdlib-only area/bilinear downscale keeping receipt text crisp.
func resizeBilinear(src image.Image, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		y0 := sb.Min.Y + y*sh/dstH
		y1 := sb.Min.Y + (y+1)*sh/dstH
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > sb.Max.Y {
			y1 = sb.Max.Y
		}
		for x := 0; x < dstW; x++ {
			x0 := sb.Min.X + x*sw/dstW
			x1 := sb.Min.X + (x+1)*sw/dstW
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if x1 > sb.Max.X {
				x1 = sb.Max.X
			}
			var rSum, gSum, bSum, aSum, count uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					r, g, b, a := src.At(sx, sy).RGBA()
					rSum += uint64(r)
					gSum += uint64(g)
					bSum += uint64(b)
					aSum += uint64(a)
					count++
				}
			}
			if count == 0 {
				continue
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8((rSum / count) >> 8),
				G: uint8((gSum / count) >> 8),
				B: uint8((bSum / count) >> 8),
				A: uint8((aSum / count) >> 8),
			})
		}
	}
	return dst
}
