//go:build windows

package main

// Рисование: сглаженные фигуры через GDI+, текст через GDI.

import (
	"math"
	"syscall"
	"unsafe"
)

var (
	gdiplus = syscall.NewLazyDLL("gdiplus.dll")
	dwmapi  = syscall.NewLazyDLL("dwmapi.dll")
	uxtheme = syscall.NewLazyDLL("uxtheme.dll")

	pGdiplusStartup         = gdiplus.NewProc("GdiplusStartup")
	pGdipCreateFromHDC      = gdiplus.NewProc("GdipCreateFromHDC")
	pGdipDeleteGraphics     = gdiplus.NewProc("GdipDeleteGraphics")
	pGdipSetSmoothingMode   = gdiplus.NewProc("GdipSetSmoothingMode")
	pGdipSetPixelOffsetMode = gdiplus.NewProc("GdipSetPixelOffsetMode")
	pGdipCreatePath         = gdiplus.NewProc("GdipCreatePath")
	pGdipDeletePath         = gdiplus.NewProc("GdipDeletePath")
	pGdipAddPathArcI        = gdiplus.NewProc("GdipAddPathArcI")
	pGdipClosePathFigure    = gdiplus.NewProc("GdipClosePathFigure")
	pGdipCreateSolidFill    = gdiplus.NewProc("GdipCreateSolidFill")
	pGdipDeleteBrush        = gdiplus.NewProc("GdipDeleteBrush")
	pGdipFillPath           = gdiplus.NewProc("GdipFillPath")

	pDwmSetWindowAttribute = dwmapi.NewProc("DwmSetWindowAttribute")
	pSetWindowTheme        = uxtheme.NewProc("SetWindowTheme")

	pBeginPaint             = user32.NewProc("BeginPaint")
	pEndPaint               = user32.NewProc("EndPaint")
	pGetClientRect          = user32.NewProc("GetClientRect")
	pFillRect               = user32.NewProc("FillRect")
	pDrawTextW              = user32.NewProc("DrawTextW")
	pCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	pCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	pDeleteDC               = gdi32.NewProc("DeleteDC")
	pSelectObject           = gdi32.NewProc("SelectObject")
	pBitBlt                 = gdi32.NewProc("BitBlt")
	pSetBkMode              = gdi32.NewProc("SetBkMode")
	pCreateSolidBrush       = gdi32.NewProc("CreateSolidBrush")
)

const (
	dtCenter   = 0x1
	dtVCenter  = 0x4
	dtWrap     = 0x10 | 0x2000 // DT_WORDBREAK | DT_EDITCONTROL: переносить и длинные имена файлов
	dtLine     = 0x20 | 0x8000 // DT_SINGLELINE | DT_END_ELLIPSIS
	dtCalcRect = 0x400
	dtNoPrefix = 0x800
)

// palette — цвета темы, 0xRRGGBB.
type palette struct {
	bg, card, line, text, muted, accent, onAccent uint32
	button, hover, ok, err, soft, track, segOn    uint32
}

var (
	lightPalette = palette{
		bg: 0xF3F3F3, card: 0xFFFFFF, line: 0xE3E3E3, text: 0x1B1B1B, muted: 0x5F5F5F, accent: 0x005FB8, onAccent: 0xFFFFFF,
		button: 0xFFFFFF, hover: 0xF0F0F0, ok: 0x0E6B0E, err: 0xB42318, soft: 0xFDF0EE, track: 0xDEDEDE, segOn: 0xFFFFFF,
	}
	darkPalette = palette{
		bg: 0x202020, card: 0x2B2B2B, line: 0x3A3A3A, text: 0xFFFFFF, muted: 0xB8B8B8, accent: 0x60CDFF, onAccent: 0x003048,
		button: 0x333333, hover: 0x3D3D3D, ok: 0x6CCB5F, err: 0xFF99A4, soft: 0x442726, track: 0x4A4A4A, segOn: 0x5A5A5A,
	}
)

type fontID int

const (
	fBody fontID = iota
	fSmall
	fBold
	fTitle
	fHead
	fontCount
)

var (
	pal   palette
	fonts [fontCount]uintptr
)

func startGdiplus() {
	in := struct {
		Version            uint32
		Debug              uintptr
		NoThread, NoCodecs int32
	}{Version: 1}
	var token uintptr
	pGdiplusStartup.Call(uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&in)), 0)
}

func makeFonts() {
	specs := [fontCount]struct{ px, weight int }{
		fBody: {14, 400}, fSmall: {12, 400}, fBold: {14, 600}, fTitle: {20, 600}, fHead: {18, 600},
	}
	for i, sp := range specs {
		old := fonts[i]
		fonts[i], _, _ = pCreateFontW.Call(uintptr(-s(sp.px)), 0, 0, 0, uintptr(sp.weight), 0, 0, 0, 1, 0, 0, 5, 0,
			uintptr(unsafe.Pointer(w("Segoe UI"))))
		if old != 0 {
			for _, c := range ui.ctls { // поля ввода могли держать старый шрифт
				if c.kind == kEdit {
					sendMsg(c.hwnd, WM_SETFONT, fonts[fBody], 0)
				}
			}
			pDeleteObject.Call(old)
		}
	}
}

func colorref(c uint32) uintptr { return rgb(c>>16&0xff, c>>8&0xff, c&0xff) }

// canvas рисует в памяти; oy — прокрутка в пикселях.
type canvas struct {
	dc uintptr
	oy int
}

// box переводит логические координаты в пиксели.
func (g *canvas) box(x, y, wd, ht int) rect {
	return rect{int32(s(x)), int32(s(y) - g.oy), int32(s(x + wd)), int32(s(y+ht) - g.oy)}
}

func (r rect) inset(n int) rect {
	d := int32(n)
	return rect{r.Left + d, r.Top + d, r.Right - d, r.Bottom - d}
}

func (g *canvas) fill(r rect, c uint32) {
	b, _, _ := pCreateSolidBrush.Call(colorref(c))
	pFillRect.Call(g.dc, uintptr(unsafe.Pointer(&r)), b)
	pDeleteObject.Call(b)
}

// round закрашивает прямоугольник со скруглёнными углами; rad — в пикселях.
func (g *canvas) round(r rect, rad int, c uint32) {
	wd, ht := int(r.Right-r.Left), int(r.Bottom-r.Top)
	if wd <= 0 || ht <= 0 {
		return
	}
	dia := min(rad*2, wd, ht)
	if dia < 2 {
		g.fill(r, c)
		return
	}
	var gr, path, brush uintptr
	pGdipCreateFromHDC.Call(g.dc, uintptr(unsafe.Pointer(&gr)))
	if gr == 0 {
		g.fill(r, c)
		return
	}
	pGdipSetSmoothingMode.Call(gr, 4)   // AntiAlias
	pGdipSetPixelOffsetMode.Call(gr, 4) // Half: ровные края по границам пикселей
	pGdipCreatePath.Call(0, uintptr(unsafe.Pointer(&path)))
	l, t := int(r.Left), int(r.Top)
	arc := func(x, y int, start float32) {
		pGdipAddPathArcI.Call(path, uintptr(x), uintptr(y), uintptr(dia), uintptr(dia),
			uintptr(math.Float32bits(start)), uintptr(math.Float32bits(90)))
	}
	arc(l, t, 180)
	arc(l+wd-dia, t, 270)
	arc(l+wd-dia, t+ht-dia, 0)
	arc(l, t+ht-dia, 90)
	pGdipClosePathFigure.Call(path)
	pGdipCreateSolidFill.Call(uintptr(0xFF000000|c), uintptr(unsafe.Pointer(&brush)))
	pGdipFillPath.Call(gr, brush, path)
	pGdipDeleteBrush.Call(brush)
	pGdipDeletePath.Call(path)
	pGdipDeleteGraphics.Call(gr)
}

// framed — прямоугольник с рамкой в один пиксель.
func (g *canvas) framed(r rect, rad int, fill, line uint32) {
	g.round(r, rad, line)
	g.round(r.inset(1), rad-1, fill)
}

func (g *canvas) text(r rect, str string, f fontID, c uint32, flags int) {
	old, _, _ := pSelectObject.Call(g.dc, fonts[f])
	pSetBkMode.Call(g.dc, 1) // TRANSPARENT
	pSetTextColor.Call(g.dc, colorref(c))
	pDrawTextW.Call(g.dc, uintptr(unsafe.Pointer(w(str))), ^uintptr(0), uintptr(unsafe.Pointer(&r)), uintptr(flags|dtNoPrefix))
	pSelectObject.Call(g.dc, old)
}

// measure — размер текста в логических единицах; wd — ширина для переноса.
func measure(str string, f fontID, wd, flags int) (int, int) {
	dc, _, _ := pGetDC.Call(app.hwnd)
	old, _, _ := pSelectObject.Call(dc, fonts[f])
	r := rect{0, 0, int32(s(wd)), 0}
	pDrawTextW.Call(dc, uintptr(unsafe.Pointer(w(str))), ^uintptr(0), uintptr(unsafe.Pointer(&r)),
		uintptr(flags|dtNoPrefix|dtCalcRect))
	pSelectObject.Call(dc, old)
	pReleaseDC.Call(app.hwnd, dc)
	up := func(px int32) int { return (int(px)*96 + app.dpi - 1) / app.dpi }
	return up(r.Right) + 1, up(r.Bottom) + 1
}

// buffered рисует в памяти и выводит готовую картинку, чтобы окно не мигало.
func buffered(dc uintptr, r rect, draw func(g *canvas)) {
	wd, ht := uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top)
	mem, _, _ := pCreateCompatibleDC.Call(dc)
	bmp, _, _ := pCreateCompatibleBitmap.Call(dc, wd, ht)
	old, _, _ := pSelectObject.Call(mem, bmp)
	draw(&canvas{dc: mem})
	pBitBlt.Call(dc, uintptr(r.Left), uintptr(r.Top), wd, ht, mem, 0, 0, 0x00CC0020) // SRCCOPY
	pSelectObject.Call(mem, old)
	pDeleteObject.Call(bmp)
	pDeleteDC.Call(mem)
}

type paintStruct struct {
	Hdc       uintptr
	Erase     int32
	Paint     rect
	Restore   int32
	IncUpdate int32
	Reserved  [32]byte
}

func paintWindow(hwnd uintptr, draws []func(*canvas), oy int) {
	var ps paintStruct
	dc, _, _ := pBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	var r rect
	pGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	if r.Right > 0 && r.Bottom > 0 {
		buffered(dc, r, func(g *canvas) {
			g.oy = oy
			g.fill(r, pal.bg)
			for _, d := range draws {
				d(g)
			}
		})
	}
	pEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
}
