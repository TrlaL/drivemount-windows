//go:build windows

// DriveMount — подключает SFTP, WebDAV или Nextcloud как диск в Проводнике Windows.
package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

func init() { runtime.LockOSThread() }

const (
	className = "DriveMountWnd"

	idTitle     = 10
	idStatus    = 11
	idType      = 19
	idURL       = 20
	idUser      = 21
	idPass      = 22
	idLetter    = 23
	idLabel     = 24
	idLblURL    = 25
	idLblUser   = 26
	idLblPass   = 27
	idHint      = 28
	idAuto      = 30
	idSave      = 31
	idTray      = 32
	idReconn    = 33
	idTest      = 40
	idConnect   = 41
	idOpen      = 42
	idMenuOpen  = 50
	idMenuConn  = 51
	idMenuShow  = 52
	idMenuExit  = 53
	idLabelBase = 60

	wmTray  = WM_APP + 1
	wmRunUI = WM_APP + 2
	wmShow  = WM_APP + 3

	stNeutral = 0
	stOK      = 1
	stErr     = 2
	stBusy    = 3

	timerSeconds = 20
	aboutEvery   = 15 // обновлять квоту раз в 15 тиков (5 минут)
)

// Порядок пунктов в списке «Тип сервера».
var serverTypes = []struct{ id, title string }{
	{"sftp", "SFTP"},
	{"nextcloud", "Nextcloud / ownCloud"},
	{"webdav", "Обычный WebDAV"},
}

type lay struct {
	h            uintptr
	x, y, wd, ht int
	title        bool
}

var app struct {
	hInst, hwnd     uintptr
	cfg             *Config
	ctrl            map[int]uintptr
	layout          []lay
	font, fontTitle uintptr
	dpi             int
	iconOn, iconOff uintptr
	iconBig         uintptr
	taskbarCreated  uint32

	busy, mounted, online bool
	checking, exiting     bool
	everMounted           bool
	mount                 *mountProc
	tgt                   *target
	obscured              string
	curPass               string
	usage                 *usage
	ticks                 int

	statusKind  int
	lastBalloon string
	nextLabelID int
	mu          sync.Mutex
	queue       []func()
}

func s(v int) int { return v * app.dpi / 96 }

func runOnUI(f func()) {
	app.mu.Lock()
	app.queue = append(app.queue, f)
	app.mu.Unlock()
	postMsg(app.hwnd, wmRunUI, 0, 0)
}

// ---------------- форматирование ----------------

// formatSize показывает объём так же, как Проводник (двоичные ГБ).
func formatSize(b int64) string {
	const gb = 1 << 30
	const mb = 1 << 20
	if b >= gb {
		return strings.Replace(fmt.Sprintf("%.1f ГБ", float64(b)/gb), ".", ",", 1)
	}
	return fmt.Sprintf("%d МБ", b/mb)
}

func usageLine() string {
	if app.usage == nil || app.usage.Total <= 0 {
		return ""
	}
	return "Занято " + formatSize(app.usage.Used) + " из " + formatSize(app.usage.Total)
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
	tip := "DriveMount — не подключено"
	switch {
	case app.mounted && app.online:
		n.HIcon = app.iconOn
		tip = "DriveMount — " + driveName() + " (" + app.cfg.Letter + ":)"
		if u := usageLine(); u != "" {
			tip += "\n" + u
		}
	case app.mounted:
		tip = "DriveMount — нет связи с сервером"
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

func showTrayMenu() {
	m, _, _ := pCreatePopupMenu.Call()
	add := func(flags uint32, id int, text string) {
		pAppendMenuW.Call(m, uintptr(flags), uintptr(id), uintptr(unsafe.Pointer(w(text))))
	}
	head := "DriveMount — не подключено"
	switch {
	case app.mounted && app.online:
		head = driveName() + " · " + app.cfg.Letter + ": — подключено"
		if u := usageLine(); u != "" {
			head += " · " + u
		}
	case app.mounted:
		head = driveName() + " · " + app.cfg.Letter + ": — нет связи"
	}
	add(MF_STRING|MF_GRAYED, 0, head)
	pAppendMenuW.Call(m, MF_SEPARATOR, 0, 0)
	if app.mounted {
		add(MF_STRING, idMenuOpen, "Открыть диск")
	}
	if !app.busy {
		if app.mounted {
			add(MF_STRING, idMenuConn, "Отключить")
		} else {
			add(MF_STRING, idMenuConn, "Подключить")
		}
	}
	add(MF_STRING, idMenuShow, "Настройки…")
	pAppendMenuW.Call(m, MF_SEPARATOR, 0, 0)
	add(MF_STRING, idMenuExit, "Выход")

	var pt point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForegroundWindow.Call(app.hwnd)
	cmd, _, _ := pTrackPopupMenu.Call(m, TPM_RIGHTBUTTON|TPM_RETURNCMD, uintptr(pt.X), uintptr(pt.Y), 0, app.hwnd, 0)
	postMsg(app.hwnd, WM_NULL, 0, 0)
	pDestroyMenu.Call(m)
	switch int(cmd) {
	case idMenuOpen:
		openDrive()
	case idMenuConn:
		if app.mounted {
			disconnect()
		} else {
			connect(false)
		}
	case idMenuShow:
		showMain()
	case idMenuExit:
		exitApp()
	}
}

// ---------------- элементы окна ----------------

func showMain() {
	pShowWindow.Call(app.hwnd, SW_SHOW)
	pShowWindow.Call(app.hwnd, SW_RESTORE)
	pSetForegroundWindow.Call(app.hwnd)
}

func setStatus(kind int, text string) {
	app.statusKind = kind
	h := app.ctrl[idStatus]
	setText(h, text)
	pInvalidateRect.Call(h, 0, 1)
}

func checked(id int) bool { return sendMsg(app.ctrl[id], BM_GETCHECK, 0, 0) == 1 }
func setChecked(id int, v bool) {
	x := uintptr(0)
	if v {
		x = 1
	}
	sendMsg(app.ctrl[id], BM_SETCHECK, x, 0)
}

func selectedLetter() string {
	cb := app.ctrl[idLetter]
	i := sendMsg(cb, CB_GETCURSEL, 0, 0)
	if int(i) < 0 {
		return ""
	}
	buf := make([]uint16, 8)
	sendMsg(cb, CB_GETLBTEXT, i, uintptr(unsafe.Pointer(&buf[0])))
	return strings.TrimSuffix(syscall.UTF16ToString(buf), ":")
}

func selectedType() string {
	i := int(sendMsg(app.ctrl[idType], CB_GETCURSEL, 0, 0))
	if i < 0 || i >= len(serverTypes) {
		return "sftp"
	}
	return serverTypes[i].id
}

func driveName() string {
	if app.cfg.Label != "" {
		return app.cfg.Label
	}
	return "Облако"
}

// applyTypeTexts меняет подписи и подсказку под выбранный тип сервера.
func applyTypeTexts() {
	switch selectedType() {
	case "sftp":
		setText(app.ctrl[idLblURL], "Адрес сервера")
		setText(app.ctrl[idHint], "Например files.example.com:22022 (без порта — 22)")
		setText(app.ctrl[idLblUser], "Логин")
		setText(app.ctrl[idLblPass], "Пароль")
	case "nextcloud":
		setText(app.ctrl[idLblURL], "Адрес сервера")
		setText(app.ctrl[idHint], "Только адрес, например https://cloud.example.com — путь допишется сам")
		setText(app.ctrl[idLblUser], "Логин (user ID)")
		setText(app.ctrl[idLblPass], "Пароль приложения")
	default:
		setText(app.ctrl[idLblURL], "Адрес папки WebDAV")
		setText(app.ctrl[idHint], "Полный адрес, например https://dav.example.com/files")
		setText(app.ctrl[idLblUser], "Логин")
		setText(app.ctrl[idLblPass], "Пароль")
	}
}

type form struct{ typ, url, user, pass, letter, label string }

func readForm() form {
	return form{
		typ:    selectedType(),
		url:    strings.TrimSpace(getText(app.ctrl[idURL])),
		user:   strings.TrimSpace(getText(app.ctrl[idUser])),
		pass:   getText(app.ctrl[idPass]),
		letter: selectedLetter(),
		label:  strings.TrimSpace(getText(app.ctrl[idLabel])),
	}
}

// formDiff: 0 — без изменений, 1 — поменялось только имя, 2 — нужно переподключение.
func formDiff() int {
	f, c := readForm(), app.cfg
	if f.typ != c.ServerType || f.url != c.URL || f.user != c.User || f.letter != c.Letter || f.pass != app.curPass {
		return 2
	}
	if f.label != c.Label {
		return 1
	}
	return 0
}

func updateConnectButton() {
	if app.ctrl[idConnect] == 0 {
		return
	}
	switch {
	case !app.mounted:
		setText(app.ctrl[idConnect], "Подключить")
	case formDiff() != 0:
		setText(app.ctrl[idConnect], "Применить")
	default:
		setText(app.ctrl[idConnect], "Отключить")
	}
}

func showMountedStatus() {
	if !app.online {
		setStatus(stErr, "● Нет связи с сервером — диск "+app.cfg.Letter+": временно недоступен")
		return
	}
	t := "● Подключено — диск " + app.cfg.Letter + ":"
	if u := usageLine(); u != "" {
		t += "\n" + u
	}
	setStatus(stOK, t)
}

func setMounted(m bool) {
	app.mounted = m
	if m {
		app.everMounted = true
		app.online = true
		showMountedStatus()
	} else {
		app.usage = nil
	}
	enable(app.ctrl[idOpen], m)
	updateConnectButton()
	trayUpdate()
}

func setBusy(b bool) {
	app.busy = b
	enable(app.ctrl[idConnect], !b)
	enable(app.ctrl[idTest], !b)
}

func openDrive() {
	pShellExecuteW.Call(0, uintptr(unsafe.Pointer(w("open"))), uintptr(unsafe.Pointer(w(app.cfg.Letter+`:\`))), 0, 0, SW_SHOWNORMAL)
}

func cfgTarget() (*target, error) { return parseTarget(app.cfg.ServerType, app.cfg.URL, app.cfg.User) }

func progressFn() func(string) {
	return func(msg string) { runOnUI(func() { setStatus(stBusy, msg) }) }
}

func uploadProgressFn() func(int) {
	progress := progressFn()
	return func(n int) { progress(fmt.Sprintf("Догружаю на сервер файлов: %d…", n)) }
}

// askStuck спрашивает, что делать, если файлы не догружаются. Вызывать не из потока окна.
func askStuck(i stuckInfo) stopAnswer {
	text := "Не удаётся узнать, все ли файлы загружены на сервер: rclone не отвечает."
	if i.Count > 0 {
		text = fmt.Sprintf("Ещё не загружено на сервер файлов: %d.", i.Count)
	}
	if i.Name != "" {
		text += "\n\nФайл: " + i.Name
	}
	if i.Reason != "" {
		text += "\nОшибка: " + i.Reason
	}
	text += "\n\nОтключить диск сейчас?\n\n" +
		"Да — отключить. Файлы останутся в кэше на этом компьютере и догрузятся, " +
		"когда снова подключишься с тем же адресом, логином и паролем.\n" +
		"Нет — подождать ещё.\n" +
		"Отмена — оставить диск подключённым."
	ch := make(chan stopAnswer, 1)
	runOnUI(func() {
		showMain()
		switch askBox(app.hwnd, text, appName, MB_YESNOCANCEL) {
		case IDYES:
			ch <- answerForce
		case IDNO:
			ch <- answerWait
		default:
			ch <- answerKeep
		}
	})
	return <-ch
}

// checkTarget проверяет подключение. Если ключ SFTP-сервера изменился, в
// интерактивном режиме спрашивает, доверять ли новому. Вызывать не из потока окна.
func checkTarget(t *target, pass string, interactive bool) error {
	err := testTarget(t, pass, false)
	var hk *hostKeyError
	if !interactive || !errors.As(err, &hk) {
		return err
	}
	text := "Ключ сервера " + t.Host + " не совпадает с запомненным.\n\n"
	if hk.New != "" {
		text += "Был: " + hk.Old + "\nСтал: " + hk.New + "\n\n"
	}
	text += "Так бывает после переустановки сервера. Но это может быть и чужой сервер, " +
		"который пытается перехватить пароль. Пароль пока не отправлен.\n\n" +
		"Доверять новому ключу? Если не знаешь, почему он изменился, выбери «Нет»."
	ch := make(chan bool, 1)
	runOnUI(func() {
		showMain()
		ch <- askBox(app.hwnd, text, appName, MB_YESNO) == IDYES
	})
	if !<-ch {
		return err
	}
	return testTarget(t, pass, true)
}

var errKept = errors.New("диск оставлен подключённым")

// ---------------- действия ----------------

func testConnection() {
	if app.busy {
		return
	}
	f := readForm()
	if f.url == "" || f.user == "" || f.pass == "" {
		setStatus(stErr, "Заполни адрес, логин и пароль")
		return
	}
	t, err := parseTarget(f.typ, f.url, f.user)
	if err != nil {
		setStatus(stErr, "✕ "+err.Error())
		return
	}
	setBusy(true)
	setStatus(stBusy, "Проверяю…")
	go func() {
		err := ensureDeps(progressFn())
		if err == nil {
			runOnUI(func() { setStatus(stBusy, "Проверяю…") })
			err = checkTarget(t, f.pass, true)
		}
		var u *usage
		if err == nil {
			if ob, e := obscure(f.pass); e == nil {
				u, _ = aboutTarget(t, ob)
			}
		}
		runOnUI(func() {
			setBusy(false)
			if err != nil {
				setStatus(stErr, "✕ "+err.Error())
				return
			}
			msg := "✓ Логин и адрес верные — можно подключать"
			if u != nil && u.Total > 0 {
				msg += "\nДоступно " + formatSize(u.Total) + ", занято " + formatSize(u.Used)
			}
			setStatus(stOK, msg)
		})
	}()
}

// connect подключает диск (или переподключает с новыми настройками).
// silent — автозапуск и переподключение: без вопросов, сообщения в трее.
func connect(silent bool) {
	if app.busy || app.exiting {
		return
	}
	f := readForm()
	if f.url == "" || f.user == "" || f.pass == "" || f.letter == "" {
		if silent {
			setStatus(stErr, "Введи пароль, чтобы подключить диск")
			balloon("Диск не подключён", "Открой DriveMount и введи пароль", true)
		} else {
			setStatus(stErr, "Заполни адрес, логин, пароль и букву диска")
		}
		showMain()
		return
	}
	if silent && !depsReady() {
		setStatus(stNeutral, "Нажми «Подключить» — нужно один раз скачать компоненты")
		showMain()
		return
	}
	t, err := parseTarget(f.typ, f.url, f.user)
	if err != nil {
		setStatus(stErr, "✕ "+err.Error())
		showMain()
		return
	}
	old := app.mount
	setBusy(true)
	setStatus(stBusy, "Подключаю…")
	progress := progressFn()

	go func() {
		oldStopped := false
		err := ensureDeps(progress)
		if err == nil {
			progress("Проверяю подключение…")
			err = checkTarget(t, f.pass, !silent)
		}
		var ob string
		if err == nil {
			ob, err = obscure(f.pass)
		}
		if err == nil && old != nil {
			progress("Отключаю старый диск…")
			if old.stop(uploadProgressFn(), askStuck) {
				oldStopped = true
				progress("Подключаю диск…")
				// Windows освобождает букву не мгновенно
				for i := 0; i < 20 && old.letter == f.letter && driveExists(f.letter); i++ {
					time.Sleep(250 * time.Millisecond)
				}
			} else {
				err = errKept
			}
		}
		if err == nil {
			removeWindowsMapping(f.letter) // подключение, оставшееся от WebDAV Mount
			if driveExists(f.letter) {
				err = fmt.Errorf("буква %s: уже занята другим диском", f.letter)
			}
		}
		var m *mountProc
		if err == nil {
			progress("Подключаю диск…")
			m, err = startMount(t, ob, f.letter, f.label)
		}
		var u *usage
		if err == nil {
			u, _ = aboutTarget(t, ob)
		}

		runOnUI(func() {
			setBusy(false)
			if oldStopped && app.mount == old {
				app.mount = nil
				setMounted(false)
			}
			if err == errKept {
				if app.mounted {
					showMountedStatus()
				}
				return
			}
			if err != nil {
				setStatus(stErr, "✕ "+err.Error())
				if silent {
					if app.lastBalloon != err.Error() {
						app.lastBalloon = err.Error()
						balloon("Диск не подключён", err.Error(), true)
					}
				} else {
					showMain()
				}
				return
			}
			c := app.cfg
			if c.SavePass {
				if oldT, e := cfgTarget(); e == nil && (oldT.Host != t.Host || c.User != f.user) {
					deletePassword(oldT.Host, c.User)
				}
				savePassword(t.Host, f.user, f.pass)
			} else {
				deletePassword(t.Host, f.user)
			}
			c.ServerType, c.URL, c.User, c.Letter, c.Label = f.typ, f.url, f.user, f.letter, f.label
			c.WantMounted = true
			c.save()
			setAutostart(c.Autostart)

			app.mount, app.tgt, app.obscured, app.curPass, app.usage = m, t, ob, f.pass, u
			app.lastBalloon = ""
			app.ticks = 0
			setMounted(true)
			watchMount(m)
			if silent {
				balloon("DriveMount", "Диск "+f.letter+": подключён", false)
			} else if old == nil {
				openDrive()
			}
		})
	}()
}

// watchMount следит, не завершился ли rclone сам (обрыв, ошибка).
func watchMount(m *mountProc) {
	go func() {
		<-m.done
		runOnUI(func() {
			if app.mount != m || m.stopping.Load() {
				return
			}
			app.mount = nil
			setMounted(false)
			msg := "Диск отключился: " + lastLogError(app.tgt).Error()
			if app.cfg.Reconnect {
				msg += " — переподключаю…"
			}
			setStatus(stErr, msg)
		})
	}()
}

func applyLabelOnly() {
	f := readForm()
	app.cfg.Label = f.label
	app.cfg.save()
	setExplorerLabel(shareName(f.label), f.label)
	updateConnectButton()
	trayUpdate()
	setStatus(stOK, "✓ Имя диска изменено (полностью — после переподключения)")
}

// unmount отключает диск, дождавшись загрузки файлов, и вызывает then.
// Если пользователь решил оставить диск подключённым, then не вызывается.
func unmount(then func()) {
	m := app.mount
	if m == nil {
		then()
		return
	}
	setBusy(true)
	setStatus(stBusy, "Отключаю диск…")
	go func() {
		stopped := m.stop(uploadProgressFn(), askStuck)
		runOnUI(func() {
			setBusy(false)
			if !stopped {
				app.exiting = false
				if app.mounted {
					showMountedStatus()
				}
				return
			}
			if app.mount == m {
				app.mount = nil
			}
			setMounted(false)
			then()
		})
	}()
}

func disconnect() {
	if app.busy {
		return
	}
	unmount(func() {
		app.cfg.WantMounted = false
		app.cfg.save()
		setStatus(stNeutral, "● Не подключено")
	})
}

func exitApp() {
	// Диск уже отключается и ждёт загрузки — дать выйти, не дожидаясь.
	if app.mount != nil && app.mount.stopping.Load() {
		if askBox(app.hwnd, "Диск ещё отключается, часть файлов может быть не загружена на сервер.\n"+
			"Они останутся в кэше и догрузятся при следующем подключении.\n\nВыйти, не дожидаясь?",
			appName, MB_YESNO) == IDYES {
			app.exiting = true
			pDestroyWindow.Call(app.hwnd)
		}
		return
	}
	if app.exiting {
		return
	}
	app.exiting = true
	if app.mount == nil {
		pDestroyWindow.Call(app.hwnd)
		return
	}
	// Диск отключится вместе с программой; WantMounted не трогаем —
	// при следующем запуске он подключится снова.
	unmount(func() { pDestroyWindow.Call(app.hwnd) })
}

func refreshUsage() {
	if app.tgt == nil || app.obscured == "" {
		return
	}
	t, ob := app.tgt, app.obscured
	go func() {
		u, err := aboutTarget(t, ob)
		if err != nil {
			return
		}
		runOnUI(func() {
			if app.mounted {
				app.usage = u
				showMountedStatus()
				trayUpdate()
			}
		})
	}()
}

func onTimer() {
	if app.busy || app.checking || app.exiting {
		return
	}
	c := app.cfg
	if app.mounted && app.tgt != nil {
		app.ticks++
		t := app.tgt
		app.checking = true
		go func() {
			ok := reachable(t.Host, t.Port)
			runOnUI(func() {
				app.checking = false
				if !app.mounted {
					return
				}
				switch {
				case !ok && app.online:
					app.online = false
					showMountedStatus()
					trayUpdate()
					balloon("DriveMount: нет связи", "Сервер "+t.Host+" не отвечает", true)
				case ok && !app.online:
					app.online = true
					showMountedStatus()
					trayUpdate()
					balloon("DriveMount", "Связь с сервером восстановлена", false)
					refreshUsage()
				case ok && app.ticks%aboutEvery == 0:
					refreshUsage()
				}
			})
		}()
		return
	}
	if !app.mounted && c.WantMounted && (c.Reconnect || !app.everMounted) &&
		getText(app.ctrl[idPass]) != "" && depsReady() {
		connect(true)
	}
}

func onCommand(id, code int) {
	switch id {
	case idTest:
		testConnection()
	case idConnect, 1:
		if app.busy {
			return
		}
		switch {
		case !app.mounted:
			connect(false)
		case formDiff() == 2:
			connect(false)
		case formDiff() == 1:
			applyLabelOnly()
		default:
			disconnect()
		}
	case idOpen:
		openDrive()
	case idURL, idUser, idPass, idLabel:
		if code == EN_CHANGE {
			updateConnectButton()
		}
	case idType:
		if code == CBN_SELCHANGE {
			applyTypeTexts()
			updateConnectButton()
		}
	case idLetter:
		if code == CBN_SELCHANGE {
			updateConnectButton()
		}
	case idAuto, idSave, idTray, idReconn:
		if code != 0 {
			return
		}
		c := app.cfg
		c.Autostart, c.SavePass, c.Tray, c.Reconnect = checked(idAuto), checked(idSave), checked(idTray), checked(idReconn)
		c.save()
		if id == idAuto && c.WantMounted {
			setAutostart(c.Autostart)
		}
		if id == idSave {
			if t, err := cfgTarget(); err == nil {
				if c.SavePass {
					if app.curPass != "" {
						savePassword(t.Host, c.User, app.curPass)
					}
				} else {
					deletePassword(t.Host, c.User)
					if c.Autostart {
						setStatus(stNeutral, "Пароль не сохранён — при запуске Windows программа попросит его ввести")
					}
				}
			}
		}
	}
}

// ---------------- DPI ----------------

func makeFonts() {
	if app.font != 0 {
		pDeleteObject.Call(app.font)
		pDeleteObject.Call(app.fontTitle)
	}
	mkFont := func(pt, weight int) uintptr {
		h := -(pt * app.dpi / 72)
		f, _, _ := pCreateFontW.Call(uintptr(h), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0, 5, 0,
			uintptr(unsafe.Pointer(w("Segoe UI"))))
		return f
	}
	app.font = mkFont(9, 400)
	app.fontTitle = mkFont(14, 600)
}

func relayout() {
	for _, l := range app.layout {
		pSetWindowPos.Call(l.h, 0, uintptr(s(l.x)), uintptr(s(l.y)), uintptr(s(l.wd)), uintptr(s(l.ht)),
			SWP_NOZORDER|SWP_NOACTIVATE)
		f := app.font
		if l.title {
			f = app.fontTitle
		}
		sendMsg(l.h, WM_SETFONT, f, 1)
	}
}

// ---------------- окно ----------------

func wndProc(hwnd, msg, wp, lp uintptr) uintptr {
	switch uint32(msg) {
	case WM_COMMAND:
		onCommand(int(wp&0xffff), int(wp>>16&0xffff))
		return 0
	case WM_CTLCOLORSTATIC:
		if lp == app.ctrl[idStatus] {
			c := rgb(0x4A, 0x4A, 0x4A)
			switch app.statusKind {
			case stOK:
				c = rgb(0x0E, 0x6B, 0x0E)
			case stErr:
				c = rgb(0xB4, 0x23, 0x18)
			case stBusy:
				c = rgb(0x00, 0x5F, 0xB8)
			}
			pSetTextColor.Call(wp, c)
		} else if lp == app.ctrl[idHint] {
			pSetTextColor.Call(wp, rgb(0x6B, 0x6B, 0x6B))
		}
		col, _, _ := pGetSysColor.Call(COLOR_WINDOW)
		pSetBkColor.Call(wp, col)
		br, _, _ := pGetSysColorBrush.Call(COLOR_WINDOW)
		return br
	case WM_DPICHANGED:
		app.dpi = int(wp & 0xffff)
		makeFonts()
		relayout()
		r := (*rect)(unsafe.Pointer(lp))
		pSetWindowPos.Call(hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
			SWP_NOZORDER|SWP_NOACTIVATE)
		return 0
	case WM_CLOSE:
		if app.cfg.Tray {
			pShowWindow.Call(hwnd, SW_HIDE)
			return 0
		}
		exitApp()
		return 0
	case WM_DESTROY:
		trayDelete()
		pPostQuitMessage.Call(0)
		return 0
	case WM_TIMER:
		onTimer()
		return 0
	case wmRunUI:
		app.mu.Lock()
		q := app.queue
		app.queue = nil
		app.mu.Unlock()
		for _, f := range q {
			f()
		}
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

func mk(class, text string, style, ex uint32, x, y, wd, ht, id int) uintptr {
	if id == 0 {
		id = idLabelBase + app.nextLabelID
		app.nextLabelID++
	}
	h, _, _ := pCreateWindowExW.Call(uintptr(ex), uintptr(unsafe.Pointer(w(class))), uintptr(unsafe.Pointer(w(text))),
		uintptr(WS_CHILD|WS_VISIBLE|style), uintptr(s(x)), uintptr(s(y)), uintptr(s(wd)), uintptr(s(ht)),
		app.hwnd, uintptr(id), app.hInst, 0)
	sendMsg(h, WM_SETFONT, app.font, 1)
	app.ctrl[id] = h
	app.layout = append(app.layout, lay{h: h, x: x, y: y, wd: wd, ht: ht})
	return h
}

func label(text string, x, y, wd int) { mk("STATIC", text, 0, 0, x, y, wd, 18, 0) }

const clientW, clientH = 420, 556

func createUI(autostart bool) {
	app.ctrl = map[int]uintptr{}
	app.hInst, _, _ = pGetModuleHandleW.Call(0)

	type iccex struct{ Size, ICC uint32 }
	ic := iccex{8, 0x40FF}
	syscall.NewLazyDLL("comctl32.dll").NewProc("InitCommonControlsEx").Call(uintptr(unsafe.Pointer(&ic)))

	dc, _, _ := pGetDC.Call(0)
	d, _, _ := pGetDeviceCaps.Call(dc, 90) // LOGPIXELSY
	pReleaseDC.Call(0, dc)
	app.dpi = int(d)
	if app.dpi <= 0 {
		app.dpi = 96
	}
	makeFonts()

	sm, _, _ := pGetSystemMetrics.Call(49)  // SM_CXSMICON
	big, _, _ := pGetSystemMetrics.Call(11) // SM_CXICON
	app.iconOn = makeIcon(int(sm), 0x005FB8)
	app.iconOff = makeIcon(int(sm), 0x8A8A8A)
	app.iconBig = makeIcon(int(big), 0x005FB8)

	cur, _, _ := pLoadCursorW.Call(0, 32512)
	wc := wndClassEx{
		LpfnWndProc:   syscall.NewCallback(wndProc),
		HInstance:     app.hInst,
		HIcon:         app.iconBig,
		HCursor:       cur,
		HbrBackground: COLOR_WINDOW + 1,
		LpszClassName: w(className),
		HIconSm:       app.iconOn,
	}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	style := uint32(WS_OVERLAPPED | WS_CAPTION | WS_SYSMENU | WS_MINIMIZEBOX)
	rc := rect{0, 0, int32(s(clientW)), int32(s(clientH))}
	pAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&rc)), uintptr(style), 0, WS_EX_CONTROLPARENT)
	ww, wh := int(rc.Right-rc.Left), int(rc.Bottom-rc.Top)
	sx, _, _ := pGetSystemMetrics.Call(0)
	sy, _, _ := pGetSystemMetrics.Call(1)
	app.hwnd, _, _ = pCreateWindowExW.Call(WS_EX_CONTROLPARENT, uintptr(unsafe.Pointer(w(className))),
		uintptr(unsafe.Pointer(w("DriveMount"))), uintptr(style),
		uintptr((int(sx)-ww)/2), uintptr((int(sy)-wh)/2), uintptr(ww), uintptr(wh), 0, 0, app.hInst, 0)

	t := mk("STATIC", "DriveMount", 0, 0, 20, 12, 380, 30, idTitle)
	app.layout[len(app.layout)-1].title = true
	sendMsg(t, WM_SETFONT, app.fontTitle, 1)
	mk("STATIC", "● Не подключено", 0, 0, 20, 44, 380, 34, idStatus)

	edit := uint32(WS_TABSTOP | ES_AUTOHSCROLL)
	label("Тип сервера", 20, 84, 380)
	tcb := mk("COMBOBOX", "", WS_TABSTOP|WS_VSCROLL|CBS_DROPDOWNLIST, 0, 20, 104, 380, 200, idType)
	for _, st := range serverTypes {
		sendMsg(tcb, CB_ADDSTRING, 0, uintptr(unsafe.Pointer(w(st.title))))
	}
	mk("STATIC", "Адрес сервера", 0, 0, 20, 140, 380, 18, idLblURL)
	mk("EDIT", "", edit, WS_EX_CLIENTEDGE, 20, 160, 380, 26, idURL)
	mk("STATIC", "", 0, 0, 20, 189, 380, 18, idHint)
	mk("STATIC", "Логин", 0, 0, 20, 214, 380, 18, idLblUser)
	mk("EDIT", "", edit, WS_EX_CLIENTEDGE, 20, 234, 380, 26, idUser)
	mk("STATIC", "Пароль", 0, 0, 20, 270, 380, 18, idLblPass)
	mk("EDIT", "", edit|ES_PASSWORD, WS_EX_CLIENTEDGE, 20, 290, 380, 26, idPass)
	label("Буква диска", 20, 326, 120)
	mk("COMBOBOX", "", WS_TABSTOP|WS_VSCROLL|CBS_DROPDOWNLIST, 0, 20, 346, 120, 240, idLetter)
	label("Имя в Проводнике", 156, 326, 244)
	mk("EDIT", "", edit, WS_EX_CLIENTEDGE, 156, 346, 244, 26, idLabel)

	cb := uint32(WS_TABSTOP | BS_AUTOCHECKBOX)
	mk("BUTTON", "Подключать при запуске Windows", cb, 0, 20, 388, 380, 24, idAuto)
	mk("BUTTON", "Запомнить пароль (Диспетчер учётных данных)", cb, 0, 20, 414, 380, 24, idSave)
	mk("BUTTON", "Сворачивать в трей при закрытии", cb, 0, 20, 440, 380, 24, idTray)
	mk("BUTTON", "Переподключать при обрыве сети", cb, 0, 20, 466, 380, 24, idReconn)

	mk("BUTTON", "Проверить", WS_TABSTOP, 0, 20, 506, 120, 32, idTest)
	mk("BUTTON", "Подключить", WS_TABSTOP|BS_DEFPUSHBUTTON, 0, 150, 506, 120, 32, idConnect)
	mk("BUTTON", "Открыть", WS_TABSTOP, 0, 280, 506, 120, 32, idOpen)

	// заполнить из настроек
	c := app.cfg
	ti := 0
	for i, st := range serverTypes {
		if st.id == c.ServerType {
			ti = i
		}
	}
	sendMsg(app.ctrl[idType], CB_SETCURSEL, uintptr(ti), 0)
	applyTypeTexts()
	setText(app.ctrl[idURL], c.URL)
	setText(app.ctrl[idUser], c.User)
	setText(app.ctrl[idLabel], c.Label)
	if t, err := cfgTarget(); err == nil && c.User != "" {
		app.curPass = loadPassword(t.Host, c.User)
		setText(app.ctrl[idPass], app.curPass)
	}
	letters := freeLetters()
	if c.Letter != "" {
		found := false
		for _, l := range letters {
			if l == c.Letter {
				found = true
			}
		}
		if !found {
			letters = append([]string{c.Letter}, letters...)
		}
	}
	combo := app.ctrl[idLetter]
	for _, l := range letters {
		sendMsg(combo, CB_ADDSTRING, 0, uintptr(unsafe.Pointer(w(l+":"))))
	}
	want := c.Letter
	if want == "" && len(letters) > 0 {
		want = letters[len(letters)-1]
		for _, l := range letters {
			if l == "N" {
				want = "N"
			}
		}
	}
	i := sendMsg(combo, CB_FINDSTRINGEXACT, ^uintptr(0), uintptr(unsafe.Pointer(w(want+":"))))
	sendMsg(combo, CB_SETCURSEL, i, 0)
	setChecked(idAuto, c.Autostart)
	setChecked(idSave, c.SavePass)
	setChecked(idTray, c.Tray)
	setChecked(idReconn, c.Reconnect)

	sendMsg(app.hwnd, WM_SETICON, 1, app.iconBig)
	sendMsg(app.hwnd, WM_SETICON, 0, app.iconOn)

	// Окно могло открыться на мониторе с другим масштабом.
	if pGetDpiForWindow.Find() == nil {
		if wd, _, _ := pGetDpiForWindow.Call(app.hwnd); wd != 0 && int(wd) != app.dpi {
			app.dpi = int(wd)
			makeFonts()
			relayout()
			rc := rect{0, 0, int32(s(clientW)), int32(s(clientH))}
			pAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&rc)), uintptr(style), 0, WS_EX_CONTROLPARENT)
			pSetWindowPos.Call(app.hwnd, 0, 0, 0, uintptr(rc.Right-rc.Left), uintptr(rc.Bottom-rc.Top),
				SWP_NOZORDER|SWP_NOACTIVATE|0x0002 /*SWP_NOMOVE*/)
		}
	}

	tc, _, _ := pRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(w("TaskbarCreated"))))
	app.taskbarCreated = uint32(tc)
	trayAdd()

	// Обновить путь в автозагрузке (программу могли перенести) и убрать записи старых версий.
	if c.Autostart && c.WantMounted {
		setAutostart(true)
	}

	setMounted(false)
	pSetTimer.Call(app.hwnd, 1, timerSeconds*1000, 0)

	if !autostart {
		showMain()
	}
	if c.WantMounted {
		connect(true) // без пароля сам покажет окно и попросит его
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
		isDlg, _, _ := pIsDialogMessageW.Call(app.hwnd, uintptr(unsafe.Pointer(&m)))
		if isDlg != 0 {
			continue
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}
