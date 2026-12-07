//go:build windows

// DriveMount — подключает SFTP, WebDAV или Nextcloud как диски в Проводнике Windows.
package main

import (
	"os"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

func init() { runtime.LockOSThread() }

const (
	className = "DriveMountWnd"
	viewClass = "DriveMountView"

	wmTray  = WM_APP + 1
	wmRunUI = WM_APP + 2
	wmShow  = WM_APP + 3

	timerTick    = 1
	timerHot     = 2
	timerSeconds = 20
	aboutEvery   = 15 // обновлять квоту раз в 15 тиков (5 минут)
)

// Порядок вкладок «Тип сервера».
var serverTypes = []struct{ id, title string }{
	{"sftp", "SFTP"},
	{"nextcloud", "Nextcloud"},
	{"webdav", "WebDAV"},
}

var app struct {
	hInst, hwnd     uintptr
	view            uintptr // прокручиваемая часть окна
	cfg             *Config
	disks           []*disk
	dpi             int
	iconOn, iconOff uintptr
	iconBig         uintptr
	taskbarCreated  uint32
	exiting, closed bool

	mu    sync.Mutex
	queue []func()
}

func s(v int) int { return v * app.dpi / 96 }

// runOnUI выполняет f в потоке окна.
func runOnUI(f func()) {
	app.mu.Lock()
	app.queue = append(app.queue, f)
	app.mu.Unlock()
	postMsg(app.hwnd, wmRunUI, 0, 0)
}

// runQueue берёт задачи по одной: пока одна из них показывает диалог,
// остальные выполняются из его цикла сообщений.
func runQueue() {
	for {
		app.mu.Lock()
		if len(app.queue) == 0 {
			app.mu.Unlock()
			return
		}
		f := app.queue[0]
		app.queue = app.queue[1:]
		app.mu.Unlock()
		f()
	}
}

// ---------------- трей ----------------

func newNID(flags uint32) notifyIconData {
	var n notifyIconData
	n.CbSize = uint32(unsafe.Sizeof(n))
	n.HWnd = app.hwnd
	n.UID = 1
	n.UFlags = flags
	n.UCallbackMessage = wmTray
	n.HIcon = app.iconOff
	tip := "DriveMount"
	for _, d := range app.disks {
		if d.mount != nil && d.online {
			n.HIcon = app.iconOn
		}
		st, _ := d.state()
		tip += "\n" + d.cfg.Letter + ": " + st
	}
	copyUTF16(n.SzTip[:], tip)
	return n
}

func trayAdd() {
	n := newNID(NIF_MESSAGE | NIF_ICON | NIF_TIP)
	pShellNotifyIconW.Call(NIM_ADD, uintptr(unsafe.Pointer(&n)))
}

func trayUpdate() {
	n := newNID(NIF_ICON | NIF_TIP)
	pShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&n)))
}

func trayDelete() {
	n := newNID(0)
	pShellNotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&n)))
}

func balloon(title, text string, isErr bool) {
	n := newNID(NIF_INFO)
	copyUTF16(n.SzInfoTitle[:], title)
	copyUTF16(n.SzInfo[:], text)
	n.DwInfoFlags = NIIF_INFO
	if isErr {
		n.DwInfoFlags = NIIF_ERROR
	}
	pShellNotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&n)))
}

// popupMenu показывает меню у точки и возвращает номер выбранного пункта
// (с единицы) или 0. Пустая строка — разделитель.
func popupMenu(x, y int32, items []string) int {
	m, _, _ := pCreatePopupMenu.Call()
	for i, text := range items {
		if text == "" {
			pAppendMenuW.Call(m, MF_SEPARATOR, 0, 0)
			continue
		}
		pAppendMenuW.Call(m, MF_STRING, uintptr(i+1), uintptr(unsafe.Pointer(w(text))))
	}
	pSetForegroundWindow.Call(app.hwnd)
	cmd, _, _ := pTrackPopupMenu.Call(m, TPM_RIGHTBUTTON|TPM_RETURNCMD, uintptr(x), uintptr(y), 0, app.hwnd, 0)
	postMsg(app.hwnd, WM_NULL, 0, 0)
	pDestroyMenu.Call(m)
	return int(cmd)
}

func showTrayMenu() {
	var items []string
	var acts []func()
	add := func(text string, f func()) {
		items = append(items, text)
		acts = append(acts, f)
	}
	for _, d := range app.disks {
		st, _ := d.state()
		add(menuText(d.cfg.Letter+":  "+d.name())+"\t"+menuText(st), func() {
			switch {
			case d.mount != nil:
				d.open()
			case d.busy:
				showDisk(d)
			default:
				d.connect(false, false)
			}
		})
	}
	if len(app.disks) > 0 {
		add("", nil)
		add("Подключить все", func() {
			for _, d := range app.disks {
				d.connect(true, false)
			}
		})
		add("Отключить все", func() {
			for _, d := range app.disks {
				d.want = false
				if d.mount != nil {
					d.disconnect()
				}
			}
			refresh()
		})
		add("", nil)
	}
	add("Открыть DriveMount", showMain)
	add("Выход", exitApp)

	var pt point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	if i := popupMenu(pt.X, pt.Y, items); i > 0 && i <= len(acts) {
		acts[i-1]()
	}
}

// ---------------- выход ----------------

func exitApp() {
	if app.exiting { // диски уже отключаются — дать выйти, не дожидаясь
		if askBox(app.hwnd, "Диски ещё отключаются, часть файлов может быть не загружена на сервер.\n"+
			"Они останутся в кэше и догрузятся при следующем подключении.\n\nВыйти, не дожидаясь?",
			appName, MB_YESNO) == IDYES {
			closeApp()
		}
		return
	}
	app.exiting = true
	for _, d := range app.disks {
		if d.mount != nil {
			d.stop(func(bool) {})
		}
	}
	exitIfDone()
}

// exitIfDone закрывает программу, когда при выходе отключились все диски.
func exitIfDone() {
	if !app.exiting {
		return
	}
	for _, d := range app.disks {
		if d.mount != nil {
			return
		}
	}
	closeApp()
}

func closeApp() {
	if !app.closed {
		app.exiting, app.closed = true, true
		pDestroyWindow.Call(app.hwnd)
	}
}

// ---------------- запуск ----------------

func wndProc(hwnd, msg, wp, lp uintptr) uintptr {
	if r, ok := commonMsg(hwnd, uint32(msg), wp, lp); ok {
		return r
	}
	switch uint32(msg) {
	case WM_PAINT:
		paintWindow(hwnd, ui.footDraws, 0)
		return 0
	case WM_MOUSEWHEEL:
		scrollTo(ui.scroll - wheelDelta(wp))
		return 0
	case WM_SETFOCUS:
		focusFirst()
		return 0
	case WM_SETTINGCHANGE:
		if ui.dark != systemDark() {
			applyTheme()
			refresh()
		}
	case WM_DPICHANGED:
		app.dpi = int(wp & 0xffff)
		makeFonts()
		r := (*rect)(unsafe.Pointer(lp))
		pSetWindowPos.Call(hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
			SWP_NOZORDER|SWP_NOACTIVATE)
		refresh()
		return 0
	case WM_CLOSE:
		if app.cfg.Tray {
			pShowWindow.Call(hwnd, SW_HIDE)
			return 0
		}
		exitApp()
		return 0
	case WM_DESTROY:
		app.closed = true
		trayDelete()
		pPostQuitMessage.Call(0)
		return 0
	case WM_TIMER:
		if wp == timerHot {
			checkHot()
		} else if !app.exiting {
			for _, d := range app.disks {
				d.tick()
			}
		}
		return 0
	case wmRunUI:
		runQueue()
		return 0
	case wmShow:
		showMain()
		return 0
	case wmTray:
		switch uint32(lp & 0xffff) {
		case WM_LBUTTONUP, WM_LBUTTONDBLCLK:
			showMain()
		case WM_RBUTTONUP:
			showTrayMenu()
		}
		return 0
	}
	if app.taskbarCreated != 0 && uint32(msg) == app.taskbarCreated {
		trayAdd()
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

func registerClass(name string, proc uintptr) {
	cur, _, _ := pLoadCursorW.Call(0, 32512)
	wc := wndClassEx{
		LpfnWndProc:   proc,
		HInstance:     app.hInst,
		HIcon:         app.iconBig,
		HCursor:       cur,
		LpszClassName: w(name),
		HIconSm:       app.iconOn,
	}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
}

func windowSize() (int, int) {
	rc := rect{0, 0, int32(s(clientW)), int32(s(clientH))}
	pAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&rc)), windowStyle, 0, WS_EX_CONTROLPARENT)
	return int(rc.Right - rc.Left), int(rc.Bottom - rc.Top)
}

const windowStyle = WS_OVERLAPPED | WS_CAPTION | WS_SYSMENU | WS_MINIMIZEBOX | WS_CLIPCHILDREN

func createUI(autostart bool) {
	app.hInst, _, _ = pGetModuleHandleW.Call(0)
	startGdiplus()

	dc, _, _ := pGetDC.Call(0)
	dpi, _, _ := pGetDeviceCaps.Call(dc, 90) // LOGPIXELSY
	pReleaseDC.Call(0, dc)
	app.dpi = int(dpi)
	if app.dpi <= 0 {
		app.dpi = 96
	}

	sm, _, _ := pGetSystemMetrics.Call(49)  // SM_CXSMICON
	big, _, _ := pGetSystemMetrics.Call(11) // SM_CXICON
	app.iconOn = makeIcon(int(sm), 0x005FB8)
	app.iconOff = makeIcon(int(sm), 0x8A8A8A)
	app.iconBig = makeIcon(int(big), 0x005FB8)

	registerClass(className, syscall.NewCallback(wndProc))
	registerClass(viewClass, syscall.NewCallback(viewProc))

	ww, wh := windowSize()
	sx, _, _ := pGetSystemMetrics.Call(0)
	sy, _, _ := pGetSystemMetrics.Call(1)
	app.hwnd, _, _ = pCreateWindowExW.Call(WS_EX_CONTROLPARENT, uintptr(unsafe.Pointer(w(className))),
		uintptr(unsafe.Pointer(w(appName))), windowStyle,
		uintptr((int(sx)-ww)/2), uintptr((int(sy)-wh)/2), uintptr(ww), uintptr(wh), 0, 0, app.hInst, 0)

	// Окно могло открыться на мониторе с другим масштабом.
	if pGetDpiForWindow.Find() == nil {
		if wd, _, _ := pGetDpiForWindow.Call(app.hwnd); wd != 0 && int(wd) != app.dpi {
			app.dpi = int(wd)
			ww, wh = windowSize()
			pSetWindowPos.Call(app.hwnd, 0, 0, 0, uintptr(ww), uintptr(wh), SWP_NOZORDER|SWP_NOACTIVATE|SWP_NOMOVE)
		}
	}
	makeFonts()
	app.view, _, _ = pCreateWindowExW.Call(WS_EX_CONTROLPARENT, uintptr(unsafe.Pointer(w(viewClass))), 0,
		WS_CHILD|WS_VISIBLE|WS_CLIPCHILDREN|WS_VSCROLL, 0, 0, uintptr(s(clientW)), uintptr(s(clientH)),
		app.hwnd, 0, app.hInst, 0)
	applyTheme()

	sendMsg(app.hwnd, WM_SETICON, 1, app.iconBig)
	sendMsg(app.hwnd, WM_SETICON, 0, app.iconOn)

	tc, _, _ := pRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(w("TaskbarCreated"))))
	app.taskbarCreated = uint32(tc)
	trayAdd()

	for _, c := range app.cfg.Disks {
		app.disks = append(app.disks, &disk{cfg: c, pass: loadPassword(c)})
	}
	// Обновить путь в автозагрузке (программу могли перенести) и убрать записи старых версий.
	setAutostart(app.cfg.Autostart && len(app.disks) > 0)

	goTo(pageList, nil)
	pSetTimer.Call(app.hwnd, timerTick, timerSeconds*1000, 0)
	if !autostart {
		showMain()
	}
	for _, d := range app.disks {
		if d.cfg.AutoConnect {
			d.connect(true, false)
		}
	}
}

func main() {
	autostart := len(os.Args) > 1 && os.Args[1] == "--autostart"

	_, _, e := pCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(w(`Local\DriveMountSingleton`))))
	if e == syscall.Errno(183) { // уже запущена → показать её окно
		if !autostart {
			h, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(w(className))), 0)
			if h != 0 {
				postMsg(h, wmShow, 0, 0)
			}
		}
		return
	}

	// Обычно DPI задаёт встроенный манифест; это запасной вариант.
	if pSetProcessDpiAwarenessContext.Find() == nil {
		pSetProcessDpiAwarenessContext.Call(^uintptr(3)) // PER_MONITOR_AWARE_V2 (-4)
	} else {
		pSetProcessDPIAware.Call()
	}

	app.cfg = loadConfig()
	createUI(autostart)

	var m msgT
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		switch m.Message {
		case WM_KEYDOWN:
			ui.keyboard = true // рамку фокуса показываем только при работе с клавиатуры
		case WM_LBUTTONDOWN:
			ui.keyboard = false
		}
		isDlg, _, _ := pIsDialogMessageW.Call(app.hwnd, uintptr(unsafe.Pointer(&m)))
		if isDlg != 0 {
			continue
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}
