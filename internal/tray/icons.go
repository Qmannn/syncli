package tray

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"runtime"
)

type iconKind int

const (
	iconSynced iconKind = iota
	iconSyncing
	iconOffline
	iconAlert
)

type iconSet struct {
	synced  []byte
	syncing []byte
	offline []byte
	alert   []byte
}

func buildIcons() iconSet {
	return iconSet{
		synced:  renderIcon(iconSynced),
		syncing: renderIcon(iconSyncing),
		offline: renderIcon(iconOffline),
		alert:   renderIcon(iconAlert),
	}
}

func renderIcon(kind iconKind) []byte {
	const size = 32
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	var bg color.NRGBA
	switch kind {
	case iconSynced:
		bg = color.NRGBA{R: 34, G: 197, B: 94, A: 255} // green
	case iconSyncing:
		bg = color.NRGBA{R: 59, G: 130, B: 246, A: 255} // blue
	case iconOffline:
		bg = color.NRGBA{R: 156, G: 163, B: 175, A: 255} // slate gray
	case iconAlert:
		bg = color.NRGBA{R: 239, G: 68, B: 68, A: 255} // red
	}
	fg := color.NRGBA{R: 255, G: 255, B: 255, A: 255}

	cx, cy := float64(size-1)/2.0, float64(size-1)/2.0
	outerR := 14.0

	// Anti-aliased filled circle background.
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) - cx
			dy := float64(y) - cy
			d := math.Hypot(dx, dy)
			if d <= outerR-0.6 {
				img.SetNRGBA(x, y, bg)
			} else if d < outerR+0.6 {
				alpha := uint8(math.Round((outerR + 0.6 - d) / 1.2 * 255.0))
				img.SetNRGBA(x, y, color.NRGBA{R: bg.R, G: bg.G, B: bg.B, A: alpha})
			}
		}
	}

	// Draw simple glyph in the center.
	switch kind {
	case iconSynced:
		// Checkmark
		drawSegment(img, 9, 16, 14, 21, 2.2, fg)
		drawSegment(img, 14, 21, 23, 11, 2.2, fg)
	case iconSyncing:
		// Hollow ring
		for y := 0; y < size; y++ {
			for x := 0; x < size; x++ {
				d := math.Hypot(float64(x)-cx, float64(y)-cy)
				if d >= 5.5 && d <= 8.5 {
					img.SetNRGBA(x, y, fg)
				}
			}
		}
	case iconOffline:
		// Horizontal pause/offline bar
		drawSegment(img, 10, 16, 22, 16, 2.2, fg)
	case iconAlert:
		// Exclamation mark
		drawSegment(img, 16, 8, 16, 18, 2.2, fg)
		drawDisc(img, 16, 23, 2.0, fg)
	}

	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	pngBytes := pngBuf.Bytes()

	// Windows systray requires ICO container (Vista+ natively supports embedded PNG inside ICO).
	if runtime.GOOS == "windows" {
		return wrapPNGInICO(pngBytes, size, size)
	}
	return pngBytes
}

func drawDisc(img *image.NRGBA, cx, cy, r float64, c color.NRGBA) {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if math.Hypot(float64(x)-cx, float64(y)-cy) <= r {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

func drawSegment(img *image.NRGBA, x1, y1, x2, y2, radius float64, c color.NRGBA) {
	b := img.Bounds()
	dx, dy := x2-x1, y2-y1
	lenSq := dx*dx + dy*dy
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			t := 0.0
			if lenSq > 0 {
				t = ((float64(x)-x1)*dx + (float64(y)-y1)*dy) / lenSq
				if t < 0 {
					t = 0
				} else if t > 1 {
					t = 1
				}
			}
			px, py := x1+t*dx, y1+t*dy
			if math.Hypot(float64(x)-px, float64(y)-py) <= radius {
				img.SetNRGBA(x, y, c)
			}
		}
	}
}

func wrapPNGInICO(pngData []byte, width, height byte) []byte {
	var buf bytes.Buffer
	// ICONDIR (6 bytes)
	buf.Write([]byte{0, 0, 1, 0, 1, 0})
	// ICONDIRENTRY (16 bytes)
	buf.Write([]byte{
		width,  // width
		height, // height
		0,      // color palette
		0,      // reserved
		1, 0,   // color planes
		32, 0, // bits per pixel
	})
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(pngData)))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(6+16))
	buf.Write(pngData)
	return buf.Bytes()
}
