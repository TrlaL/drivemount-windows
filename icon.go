//go:build windows

package main

import (
	"math"
	"unsafe"
)

func inRoundRect(x, y, m, r float64) bool {
	lo, hi := m, 1-m
	if x < lo || x > hi || y < lo || y > hi {
		return false
	}
	cx := math.Max(lo+r, math.Min(x, hi-r))
	cy := math.Max(lo+r, math.Min(y, hi-r))
	return (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r*r
}

func inCloud(x, y float64) bool {
	c := func(cx, cy, r float64) bool { return (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r*r }
	return c(0.35, 0.60, 0.15) || c(0.54, 0.48, 0.20) || c(0.70, 0.61, 0.13) ||
		(x >= 0.35 && x <= 0.70 && y >= 0.60 && y <= 0.74)
}

// makeIcon draws a rounded square of colour bg (0xRRGGBB) with a white cloud.
func makeIcon(size int, bg uint32) uintptr {
	const ss = 4
	pix := make([]uint32, size*size)
	br, bgc, bb := float64(bg>>16&0xff), float64(bg>>8&0xff), float64(bg&0xff)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var a, wc float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					fx := (float64(x) + (float64(sx)+0.5)/ss) / float64(size)
					fy := (float64(y) + (float64(sy)+0.5)/ss) / float64(size)
					if inRoundRect(fx, fy, 0.03, 0.22) {
						a++
						if inCloud(fx, fy) {
							wc++
						}
					}
				}
			}
			if a == 0 {
				continue
			}
			t := wc / a
			al := a / (ss * ss)
			r := uint32((br + (255-br)*t) * al)
			g := uint32((bgc + (255-bgc)*t) * al)
			b := uint32((bb + (255-bb)*t) * al)
			pix[y*size+x] = uint32(al*255)<<24 | r<<16 | g<<8 | b
		}
	}

	bmi := bitmapInfoHeader{BiSize: 40, BiWidth: int32(size), BiHeight: -int32(size), BiPlanes: 1, BiBitCount: 32}
	var bits unsafe.Pointer
	hbm, _, _ := pCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bmi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hbm == 0 || bits == nil {
		return 0
	}
	copy(unsafe.Slice((*uint32)(bits), size*size), pix)

	rowBytes := ((size + 15) / 16) * 2
	mask := make([]byte, rowBytes*size)
	hmask, _, _ := pCreateBitmap.Call(uintptr(size), uintptr(size), 1, 1, uintptr(unsafe.Pointer(&mask[0])))

	ii := iconInfo{FIcon: 1, HbmMask: hmask, HbmColor: hbm}
	h, _, _ := pCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	pDeleteObject.Call(hbm)
	pDeleteObject.Call(hmask)
	return h
}
