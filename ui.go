//go:build windows

package main

// Окно: refresh() заново описывает текущую страницу, а syncControls создаёт,
// двигает и удаляет элементы так, чтобы окно ей соответствовало.
// Кнопки — обычные BUTTON с собственной отрисовкой: Tab, пробел и Enter
// работают как везде.

import (
	"strings"
	"unicode"
	"unsafe"
)

const (
	clientW, clientH = 400, 540
	footerH          = 64
	margin           = 20
	contentW         = clientW - 2*margin
)

type pageID int

const (
	pageList pageID = iota
	pageDisk
	pageForm
	pageSettings
)

type kind int

const (
	kButton  kind = iota
	kPrimary      // главная кнопка, срабатывает и по Enter
	kLink
	kDanger
	kToggle
	kSeg
	kSelect
	kDisk
	kEdit
)

// item — описание элемента; координаты логические.
type item struct {
	key          string
	kind         kind
	x, y, wd, ht int
	text         string
	on           bool // включён (переключатель, вкладка)
	off          bool // недоступен
	pass         bool // поле пароля
	bg           uint32
	disk         *disk
	click        func()
}

type control struct {
	item
	hwnd   uintptr
	id     int
	shown  string
	footer bool
}

type formState struct {
	disk     *disk // nil — новый диск
	typ      string
	letter   string
	savePass bool
	busy     bool
	msg      string
	msgKind  int
}

var ui struct {
	page pageID
	disk *disk
	form *formState

	items, footItems []item
	draws, footDraws []func(*canvas)
	height           int // высота содержимого, логическая
	scroll           int // в пикселях

	ctls     map[string]*control
	byID     map[int]*control
	nextID   int
	hot      uintptr
	keyboard bool
	focusKey string // последний элемент с фокусом: вернуть после Alt+Tab
	dark     bool
	building bool
	again    bool
	reset    bool    // сменилась страница: создать все элементы заново
	brush    uintptr // фон полей ввода
}

var (
	pRedrawWindow        = user32.NewProc("RedrawWindow")
	pSetFocus            = user32.NewProc("SetFocus")
	pGetFocus            = user32.NewProc("GetFocus")
	pGetForegroundWindow = user32.NewProc("GetForegroundWindow")
	pWindowFromPoint     = user32.NewProc("WindowFromPoint")
	pGetWindowRect       = user32.NewProc("GetWindowRect")
	pSetScrollInfo       = user32.NewProc("SetScrollInfo")
	pGetScrollInfo       = user32.NewProc("GetScrollInfo")
	pKillTimer           = user32.NewProc("KillTimer")
)

// capital делает первую букву заглавной: тексты ошибок начинаются со строчной.
func capital(t string) string {
	r := []rune(t)
	if len(r) > 0 {
		r[0] = unicode.ToUpper(r[0])
	}
	return string(r)
}

func menuText(t string) string { return strings.ReplaceAll(t, "&", "&&") }

func showMain() {
	pShowWindow.Call(app.hwnd, SW_SHOW)
	pShowWindow.Call(app.hwnd, SW_RESTORE)
	pSetForegroundWindow.Call(app.hwnd)
}

func showDisk(d *disk) {
	if ui.page != pageDisk || ui.disk != d {
		goTo(pageDisk, d)
	}
	refresh()
	showMain()
}

func goTo(p pageID, d *disk) {
	ui.page, ui.disk, ui.form, ui.scroll, ui.reset = p, d, nil, 0, true
	ui.focusKey = ""
	refresh()
	focusFirst()
}

// openForm открывает настройки подключения; d == nil — новый диск.
func openForm(d *disk) {
	f := &formState{disk: d, typ: "sftp", savePass: true}
	if d != nil {
		f.typ, f.letter, f.savePass = d.cfg.ServerType, d.cfg.Letter, d.cfg.SavePass
	} else if l := lettersFor(nil); len(l) > 0 {
		f.letter = l[len(l)-1]
		for _, x := range l {
			if x == "N" {
				f.letter = x
			}
		}
	}
	ui.page, ui.disk, ui.form, ui.scroll, ui.reset = pageForm, d, f, 0, true
	ui.focusKey = ""
	refresh()
	focusFirst()
}

func goBack() {
	if ui.page == pageForm && ui.disk != nil {
		goTo(pageDisk, ui.disk)
	} else if ui.page != pageList {
		goTo(pageList, nil)
	}
}

// lettersFor — буквы, которые можно выбрать для диска.
func lettersFor(d *disk) []string {
	used := map[string]bool{}
	for _, o := range app.disks {
		if o != d {
			used[o.cfg.Letter] = true
		}
	}
	var out []string
	own := false
	for _, l := range freeLetters() {
		if !used[l] {
			out = append(out, l)
			own = own || (d != nil && l == d.cfg.Letter)
		}
	}
	if d != nil && !own {
		out = append([]string{d.cfg.Letter}, out...)
	}
	return out
}

// ---------------- страницы ----------------

func add(it item)            { ui.items = append(ui.items, it) }
func addFoot(it item)        { ui.footItems = append(ui.footItems, it) }
func draw(f func(g *canvas)) { ui.draws = append(ui.draws, f) }

func drawText(x, y, wd, ht int, t string, f fontID, c uint32, flags int) {
	draw(func(g *canvas) { g.text(g.box(x, y, wd, ht), t, f, c, flags) })
}

func drawCard(y, ht int) {
	draw(func(g *canvas) { g.framed(g.box(margin, y, contentW, ht), s(6), pal.card, pal.line) })
}

func drawBar(x, y, wd int, u *usage) {
	draw(func(g *canvas) {
		r := g.box(x, y, wd, 4)
		g.round(r, s(2), pal.track)
		part := float64(u.Used) / float64(u.Total)
		r.Right = r.Left + int32(float64(r.Right-r.Left)*max(0, min(1, part)))
		g.round(r, s(2), pal.accent)
	})
}

func drawLetter(g *canvas, r rect, d *disk) {
	bg, fg := pal.accent, pal.onAccent
	if d.mount == nil {
		bg, fg = pal.track, pal.text
	}
	g.round(r, s(8), bg)
	g.text(r, d.cfg.Letter+":", fTitle, fg, dtCenter|dtVCenter|dtLine)
}

func stateColor(k int) uint32 {
	switch k {
	case stOK:
		return pal.ok
	case stErr:
		return pal.err
	case stBusy:
		return pal.accent
	}
	return pal.muted
}

func hasUsage(d *disk) bool { return d.mount != nil && d.usage != nil && d.usage.Total > 0 }

func addLink(key, text string, right bool, y int, bg uint32, k kind, off bool, click func()) {
	wd, _ := measure(text, fBody, 1000, dtLine)
	x := margin - 6
	if right {
		x = clientW - margin - wd - 6
		if bg == pal.card {
			x -= 10
		}
	}
	add(item{key: key, kind: k, x: x, y: y, wd: wd + 12, ht: 28, text: text, bg: bg, off: off, click: click})
}

func backLink() {
	text := "←  Диски"
	if ui.page == pageForm && ui.disk != nil {
		text = "←  " + ui.disk.name()
	}
	if len([]rune(text)) > 40 {
		text = string([]rune(text)[:40]) + "…"
	}
	addLink("back", text, false, 6, pal.bg, kLink, false, goBack)
}

// footer — одна или две кнопки внизу.
func footer(items ...item) {
	wd := (contentW - 8*(len(items)-1)) / len(items)
	for i, it := range items {
		it.x, it.y, it.wd, it.ht = margin+i*(wd+8), clientH-footerH+16, wd, 32
		it.bg = pal.bg
		addFoot(it)
	}
	ui.footDraws = append(ui.footDraws, func(g *canvas) {
		r := g.box(0, clientH-footerH, clientW, footerH)
		r.Bottom = r.Top + 1
		g.fill(r, pal.line)
	})
}

func buildList() {
	addFooter := func() {
		footer(item{key: "add", kind: kPrimary, text: "Добавить диск", click: func() { openForm(nil) }})
	}
	addLink("settings", "Настройки", true, 14, pal.bg, kLink, false, func() { goTo(pageSettings, nil) })
	if len(app.disks) == 0 {
		draw(func(g *canvas) {
			r := g.box((clientW-64)/2, 130, 64, 64)
			g.round(r, s(14), 0x005FB8)
			circle := func(cx, cy, rad int) { // облако, как на значке программы
				g.round(g.box((clientW-64)/2+cx-rad, 130+cy-rad, 2*rad, 2*rad), s(rad), 0xFFFFFF)
			}
			circle(22, 38, 10)
			circle(35, 31, 13)
			circle(45, 39, 9)
			g.fill(g.box((clientW-64)/2+22, 130+38, 23, 10), 0xFFFFFF)
		})
		drawText(margin, 212, contentW, 30, "Дисков пока нет", fTitle, pal.text, dtCenter|dtLine)
		drawText(margin, 248, contentW, 44, "Подключи SFTP, Nextcloud или WebDAV,\nи он появится в Проводнике как обычный диск.",
			fBody, pal.muted, dtCenter|dtWrap)
		addFooter()
		return
	}
	drawText(margin, 12, 200, 30, "Диски", fTitle, pal.text, dtLine|dtVCenter)
	y := 52
	for _, d := range app.disks {
		ht := 84
		if hasUsage(d) {
			ht = 96
			drawCard(y, ht)
			drawBar(margin+16, y+80, contentW-32, d.usage)
		} else {
			drawCard(y, ht)
		}
		st, _ := d.state()
		add(item{key: "disk:" + d.cfg.ID, kind: kDisk, x: margin + 6, y: y + 6, wd: contentW - 134, ht: 70,
			text: d.name() + ", " + st, bg: pal.card, disk: d, click: func() { goTo(pageDisk, d) }})
		act := item{key: "act:" + d.cfg.ID, kind: kButton, x: clientW - margin - 16 - 104, y: y + 26, wd: 104, ht: 32, bg: pal.card}
		switch {
		case d.busy || d.problem != nil:
			act.text, act.click = "Подробнее", func() { goTo(pageDisk, d) }
		case d.mount != nil:
			act.text, act.click = "Открыть", d.open
		default:
			act.text, act.click = "Подключить", func() { d.connect(false, false) }
		}
		add(act)
		y += ht + 10
	}
	ui.height = y + 2
	addFooter()
}

// diskSubtitle — третья строка в списке.
func diskSubtitle(d *disk) string {
	switch {
	case d.problem != nil:
		return d.problem.Name
	case d.mount == nil && !d.busy && d.err != "":
		return capital(d.err)
	case hasUsage(d):
		return formatSize(d.usage.Used) + " из " + formatSize(d.usage.Total)
	}
	return d.serverLine()
}

func buildDisk() {
	d := ui.disk
	backLink()
	st, k := d.state()

	// карточка состояния; высота зависит от текста ошибки
	const cardY = 40
	inner := contentW - 32
	top := len(ui.draws)
	cy := cardY + 80
	note := func(title, text, hint string) {
		_, th := measure(text, fBody, inner-24, dtWrap)
		box, ty := th+20, cy+10
		if title != "" {
			_, hh := measure(title, fBold, inner-24, dtWrap)
			box += hh
			ty += hh
		}
		by := cy
		draw(func(g *canvas) { g.round(g.box(margin+16, by, inner, box), s(4), pal.soft) })
		if title != "" {
			drawText(margin+28, by+10, inner-24, ty-by-10, title, fBold, pal.text, dtWrap)
		}
		drawText(margin+28, ty, inner-24, th, text, fBody, pal.text, dtWrap)
		cy += box + 8
		if hint != "" {
			_, hh := measure(hint, fSmall, inner, dtWrap)
			drawText(margin+16, cy, inner, hh, hint, fSmall, pal.muted, dtWrap)
			cy += hh + 8
		}
		cy += 6
	}
	switch {
	case d.problem != nil:
		note(d.problem.Name, explainUpload(d.problem.Reason),
			"Если отключить диск сейчас, файлы останутся в кэше и догрузятся при следующем подключении с тем же адресом, логином и паролем.")
	case d.mount == nil && !d.busy && d.err != "":
		note("", capital(d.err), "")
	case hasUsage(d):
		drawBar(margin+16, cy+6, inner, d.usage)
		drawText(margin+16, cy+16, inner, 18, "Занято "+formatSize(d.usage.Used)+" из "+formatSize(d.usage.Total),
			fSmall, pal.muted, dtLine)
		cy += 46
	}
	cardH := cy - cardY
	card := func(g *canvas) { g.framed(g.box(margin, cardY, contentW, cardH), s(6), pal.card, pal.line) }
	ui.draws = append(ui.draws[:top:top], append([]func(*canvas){card}, ui.draws[top:]...)...)
	draw(func(g *canvas) { drawLetter(g, g.box(margin+16, cardY+16, 48, 48), d) })
	drawText(margin+78, cardY+15, inner-62, 26, d.name(), fHead, pal.text, dtLine)
	drawText(margin+78, cardY+41, inner-62, 22, st, fBody, stateColor(k), dtLine)
	y := cy + 10

	drawCard(y, 60)
	drawText(margin+16, y+10, 230, 20, d.cfg.User, fBody, pal.text, dtLine)
	drawText(margin+16, y+32, 230, 18, d.serverLine(), fSmall, pal.muted, dtLine)
	addLink("edit", "Изменить", true, y+16, pal.card, kLink, d.busy, func() { openForm(d) })
	y += 70

	drawCard(y, 88)
	toggle("auto", "Подключать автоматически", y+2, &d.cfg.AutoConnect)
	toggle("reconnect", "Переподключать при обрыве сети", y+44, &d.cfg.Reconnect)
	y += 94
	if d.stopping && d.problem != nil {
		addLink("keep", "Оставить подключённым", false, y, pal.bg, kLink, false, func() { d.answer(answerKeep) })
	} else {
		addLink("remove", "Удалить диск из программы", false, y, pal.bg, kDanger, d.busy, d.remove)
	}
	ui.height = y + 36

	switch {
	case d.stopping && d.problem != nil:
		footer(item{key: "force", text: "Отключить сейчас", click: func() { d.answer(answerForce) }},
			item{key: "wait", kind: kPrimary, text: "Повторить", click: func() { d.answer(answerWait) }})
	case d.stopping:
		footer(item{key: "keep2", text: "Не отключать", click: func() { d.answer(answerKeep) }},
			item{key: "force", text: "Не ждать", click: func() { d.answer(answerForce) }})
	case d.busy:
		footer(item{key: "connect", kind: kPrimary, text: "Подключаю…", off: true})
	case d.mount != nil && d.problem != nil:
		footer(item{key: "disconnect", text: "Отключить", click: d.disconnect},
			item{key: "retry", kind: kPrimary, text: "Повторить", click: d.retry})
	case d.mount != nil:
		footer(item{key: "disconnect", text: "Отключить", click: d.disconnect},
			item{key: "open", kind: kPrimary, text: "Открыть диск", click: d.open})
	default:
		footer(item{key: "connect", kind: kPrimary, text: "Подключить", click: func() { d.connect(false, false) }})
	}
}

// toggle — строка с переключателем настройки, которая сохраняется сразу.
func toggle(key, text string, y int, v *bool) {
	add(item{key: key, kind: kToggle, x: margin + 6, y: y, wd: contentW - 12, ht: 42, text: text, on: *v, bg: pal.card,
		click: func() {
			*v = !*v
			saveConfig()
			refresh()
		}})
}

func buildSettings() {
	backLink()
	drawText(margin, 38, contentW, 30, "Настройки", fTitle, pal.text, dtLine|dtVCenter)
	drawCard(78, 88)
	toggle("autostart", "Запускать вместе с Windows", 80, &app.cfg.Autostart)
	toggle("tray", "Сворачивать в трей при закрытии", 122, &app.cfg.Tray)
	row := func(y int, key, title, sub, path string) {
		drawCard(y, 60)
		drawText(margin+16, y+10, 250, 20, title, fBody, pal.text, dtLine)
		drawText(margin+16, y+32, 250, 18, sub, fSmall, pal.muted, dtLine)
		addLink(key, "Открыть", true, y+16, pal.card, kLink, false, func() { shellOpen(path) })
	}
	row(176, "cache", "Кэш на этом компьютере", "До 10 ГБ на каждый диск", cacheDir())
	row(246, "logs", "Журналы ошибок", "Файлы rclone-….log", appDir())
	ui.height = 316
}

func buildForm() {
	f := ui.form
	var url, user, pass, label string
	title, action := "Новый диск", "Подключить"
	label = "Облако"
	if d := f.disk; d != nil {
		url, user, pass, label = d.cfg.URL, d.cfg.User, d.pass, d.cfg.Label
		title = "Подключение"
		if d.mount != nil {
			action = "Применить"
		}
	}
	backLink()
	drawText(margin, 34, contentW, 30, title, fTitle, pal.text, dtLine|dtVCenter)

	draw(func(g *canvas) { g.round(g.box(margin, 72, contentW, 34), s(6), pal.track) })
	segW := (contentW - 6) / len(serverTypes)
	for i, st := range serverTypes {
		add(item{key: "type:" + st.id, kind: kSeg, x: margin + 3 + i*segW, y: 75, wd: segW, ht: 28, text: st.title,
			on: f.typ == st.id, off: f.busy, bg: pal.track, click: func() {
				f.typ, f.msg = st.id, ""
				refresh()
			}})
	}

	field := func(key, name string, x, y, wd int, text string, password bool) {
		drawText(x, y, wd, 20, name, fBody, pal.text, dtLine)
		draw(func(g *canvas) {
			r := g.box(x, y+22, wd, 32)
			g.framed(r, s(4), pal.card, pal.line)
			under, c := r, pal.muted
			under.Left, under.Right = r.Left+int32(s(2)), r.Right-int32(s(2))
			under.Top = r.Bottom - 1
			if h, _, _ := pGetFocus.Call(); ui.ctls[key] != nil && ui.ctls[key].hwnd == h {
				under.Top, c = r.Bottom-int32(s(2)), pal.accent
			}
			g.fill(under, c)
		})
		add(item{key: key, kind: kEdit, x: x + 10, y: y + 28, wd: wd - 20, ht: 20, text: text, pass: password, off: f.busy})
	}
	urlName, hint, userName, passName := "Адрес сервера", "Например files.example.com:2022, без порта — 22", "Логин", "Пароль"
	switch f.typ {
	case "nextcloud":
		hint = "Только адрес, например https://cloud.example.com"
		userName, passName = "Логин (user ID)", "Пароль приложения"
	case "webdav":
		urlName, hint = "Адрес папки WebDAV", "Полный адрес, например https://dav.example.com/files"
	}
	field("url", urlName, margin, 114, contentW, url, false)
	drawText(margin, 171, contentW, 18, hint, fSmall, pal.muted, dtLine)
	field("user", userName, margin, 194, contentW, user, false)
	field("pass", passName, margin, 256, contentW, pass, true)
	drawText(margin, 318, 96, 20, "Буква", fBody, pal.text, dtLine)
	add(item{key: "letter", kind: kSelect, x: margin, y: 340, wd: 96, ht: 32, text: f.letter + ":", off: f.busy, bg: pal.bg,
		click: chooseLetter})
	field("label", "Имя в Проводнике", margin+108, 318, contentW-108, label, false)
	add(item{key: "save", kind: kToggle, x: margin - 10, y: 378, wd: contentW + 20, ht: 40, text: "Запомнить пароль",
		on: f.savePass, off: f.busy, bg: pal.bg, click: func() {
			f.savePass = !f.savePass
			refresh()
		}})
	ui.height = 422
	if f.msg != "" {
		_, ht := measure(f.msg, fBody, contentW, dtWrap)
		drawText(margin, 422, contentW, ht, f.msg, fBody, stateColor(f.msgKind), dtWrap)
		ui.height += ht + 6
	}
	footer(item{key: "test", text: "Проверить", off: f.busy, click: func() { submitForm(true) }},
		item{key: "submit", kind: kPrimary, text: action, off: f.busy, click: func() { submitForm(false) }})
}

func chooseLetter() {
	f, c := ui.form, ui.ctls["letter"]
	if f == nil || c == nil {
		return
	}
	letters := lettersFor(f.disk)
	names := make([]string, len(letters))
	for i, l := range letters {
		names[i] = l + ":"
	}
	var r rect
	pGetWindowRect.Call(c.hwnd, uintptr(unsafe.Pointer(&r)))
	if i := popupMenu(r.Left, r.Bottom, names); i > 0 {
		f.letter = letters[i-1]
		refresh()
	}
}

func fieldText(key string) string {
	if c := ui.ctls[key]; c != nil {
		return getText(c.hwnd)
	}
	return ""
}

// submitForm проверяет подключение и, если testOnly == false, сохраняет его.
func submitForm(testOnly bool) {
	f := ui.form
	if f == nil || f.busy {
		return
	}
	say := func(kind int, text string) {
		f.msg, f.msgKind = capital(text), kind
		refresh()
		if ui.form == f {
			scrollTo(1 << 20) // сообщение внизу формы
		}
	}
	d := f.disk
	v := &formValues{typ: f.typ, url: strings.TrimSpace(fieldText("url")), user: strings.TrimSpace(fieldText("user")),
		pass: fieldText("pass"), letter: f.letter, label: strings.TrimSpace(fieldText("label")), savePass: f.savePass}
	t, err := v.validate(d)
	if err != nil {
		say(stErr, err.Error())
		return
	}
	if !testOnly && d != nil && d.mount != nil && !v.needsReconnect(d) {
		// Имя в Проводнике и сохранение пароля меняются без переподключения.
		v.saveTo(d)
		setExplorerLabel(d.share, d.name())
		goTo(pageDisk, d)
		return
	}
	f.busy = true
	say(stBusy, "Проверяю…")
	go func() {
		err := ensureDeps(func(m string) { runOnUI(func() { say(stBusy, m) }) })
		if err == nil {
			runOnUI(func() { say(stBusy, "Проверяю…") })
			err = checkTarget(t, v.pass, true)
		}
		var u *usage
		if err == nil && testOnly {
			if ob, e := obscure(v.pass); e == nil {
				u, _ = aboutTarget(t, ob)
			}
		}
		runOnUI(func() {
			f.busy = false
			if ui.form != f { // форму закрыли, не дождавшись
				return
			}
			switch {
			case err != nil:
				say(stErr, err.Error())
			case testOnly:
				msg := "Адрес и логин верные — можно подключать"
				if u != nil && u.Total > 0 {
					msg += "\nЗанято " + formatSize(u.Used) + " из " + formatSize(u.Total)
				}
				say(stOK, msg)
			case d != nil && d.busy:
				say(stErr, "диск сейчас подключается — попробуй ещё раз через несколько секунд")
			default:
				v.apply(d)
			}
		})
	}()
}

// ---------------- обновление окна ----------------

func refresh() {
	if app.view == 0 || app.closed {
		return
	}
	if ui.building { // вызов из обработчика, сработавшего во время перестройки
		ui.again = true
		return
	}
	ui.building = true
	ui.items, ui.footItems, ui.draws, ui.footDraws, ui.height = nil, nil, nil, nil, 0
	switch ui.page {
	case pageList:
		buildList()
	case pageDisk:
		buildDisk()
	case pageForm:
		buildForm()
	case pageSettings:
		buildSettings()
	}
	viewH := s(clientH)
	if len(ui.footItems) > 0 {
		viewH = s(clientH - footerH)
	}
	pSetWindowPos.Call(app.view, 0, 0, 0, uintptr(s(clientW)), uintptr(viewH), SWP_NOZORDER|SWP_NOACTIVATE)
	ui.scroll = max(0, min(ui.scroll, s(ui.height)-viewH))
	si := scrollInfo{Mask: 7, Max: int32(max(0, s(ui.height)-1)), Page: uint32(viewH), Pos: int32(ui.scroll)}
	si.Size = uint32(unsafe.Sizeof(si))
	pSetScrollInfo.Call(app.view, 1, uintptr(unsafe.Pointer(&si)), 1)
	syncControls()
	ui.building = false
	pRedrawWindow.Call(app.hwnd, 0, 0, 0x1|0x80) // RDW_INVALIDATE | RDW_ALLCHILDREN
	trayUpdate()
	if ui.again {
		ui.again = false
		refresh()
	}
}

func syncControls() {
	if ui.ctls == nil {
		ui.ctls, ui.byID, ui.nextID = map[string]*control{}, map[int]*control{}, 100
	}
	// Элементы разных страниц не переиспользуются: у полей ввода свой текст.
	keep := map[string]bool{}
	for _, it := range append(append([]item{}, ui.items...), ui.footItems...) {
		keep[it.key] = true
	}
	for key, c := range ui.ctls {
		if !keep[key] || ui.reset {
			c.dropFocus()
			delete(ui.ctls, key)
			delete(ui.byID, c.id)
			pDestroyWindow.Call(c.hwnd)
		}
	}
	ui.reset = false
	// after — за каким окном ставить первый элемент: порядок окон задаёт порядок Tab
	place := func(items []item, parent, after uintptr, footer bool, scroll int) {
		for _, it := range items {
			c := ui.ctls[it.key]
			if c == nil {
				c = &control{id: ui.nextID, footer: footer, shown: it.text}
				ui.nextID++
				class, style := "BUTTON", uint32(BS_OWNERDRAW|BS_NOTIFY)
				if it.kind == kEdit {
					class, style = "EDIT", ES_AUTOHSCROLL
					if it.pass {
						style |= ES_PASSWORD
					}
				}
				c.item = it
				ui.ctls[it.key], ui.byID[c.id] = c, c
				c.hwnd, _, _ = pCreateWindowExW.Call(0, uintptr(unsafe.Pointer(w(class))), uintptr(unsafe.Pointer(w(it.text))),
					uintptr(WS_CHILD|WS_VISIBLE|WS_TABSTOP|WS_CLIPSIBLINGS|style), 0, 0, 0, 0, parent, uintptr(c.id), app.hInst, 0)
				sendMsg(c.hwnd, WM_SETFONT, fonts[fBody], 0)
			}
			wasOff := c.off
			c.item = it
			if it.kind != kEdit && c.shown != it.text {
				c.shown = it.text
				setText(c.hwnd, it.text) // для экранных дикторов
			}
			if it.kind == kEdit {
				ro := uintptr(0)
				if it.off {
					ro = 1
				}
				sendMsg(c.hwnd, EM_SETREADONLY, ro, 0)
			} else if it.off || wasOff {
				if it.off {
					c.dropFocus()
				}
				enable(c.hwnd, !it.off)
			}
			x, y := s(it.x), s(it.y)
			pSetWindowPos.Call(c.hwnd, after, uintptr(x), uintptr(y-scroll), uintptr(s(it.x+it.wd)-x), uintptr(s(it.y+it.ht)-y),
				SWP_NOACTIVATE)
			after = c.hwnd
		}
	}
	place(ui.items, app.view, 0, false, ui.scroll)
	place(ui.footItems, app.hwnd, app.view, true, 0)
}

// dropFocus уводит фокус с элемента, который сейчас исчезнет или отключится,
// иначе клавиатура перестанет работать.
func (c *control) dropFocus() {
	if h, _, _ := pGetFocus.Call(); h == c.hwnd {
		pSetFocus.Call(app.hwnd)
	}
}

func applyTheme() {
	ui.dark = systemDark()
	pal = lightPalette
	theme, dark := "Explorer", uint32(0)
	if ui.dark {
		pal = darkPalette
		theme, dark = "DarkMode_Explorer", 1
	}
	if ui.brush != 0 {
		pDeleteObject.Call(ui.brush)
	}
	ui.brush, _, _ = pCreateSolidBrush.Call(colorref(pal.card))
	if pDwmSetWindowAttribute.Find() == nil {
		// Тёмный заголовок: 20, в старых сборках Windows 10 — 19.
		r, _, _ := pDwmSetWindowAttribute.Call(app.hwnd, 20, uintptr(unsafe.Pointer(&dark)), 4)
		if r != 0 {
			pDwmSetWindowAttribute.Call(app.hwnd, 19, uintptr(unsafe.Pointer(&dark)), 4)
		}
		caption := uint32(colorref(pal.bg)) // цвет заголовка, только Windows 11
		pDwmSetWindowAttribute.Call(app.hwnd, 35, uintptr(unsafe.Pointer(&caption)), 4)
	}
	if pSetWindowTheme.Find() == nil {
		pSetWindowTheme.Call(app.view, uintptr(unsafe.Pointer(w(theme))), 0)
	}
}

// focusFirst возвращает фокус последнему элементу или первому полю формы.
func focusFirst() {
	fg, _, _ := pGetForegroundWindow.Call()
	if fg != app.hwnd || app.closed || ui.building {
		return
	}
	target := app.hwnd
	if c := ui.ctls["url"]; c != nil && ui.page == pageForm {
		target = c.hwnd
	}
	if c := ui.ctls[ui.focusKey]; c != nil && !c.off {
		target = c.hwnd
	}
	if h, _, _ := pGetFocus.Call(); h != target {
		pSetFocus.Call(target)
	}
}

// ---------------- сообщения ----------------

type drawItemStruct struct {
	CtlType, CtlID, ItemID, Action, State uint32
	Hwnd, Hdc                             uintptr
	Rc                                    rect
	Data                                  uintptr
}

type scrollInfo struct {
	Size, Mask uint32
	Min, Max   int32
	Page       uint32
	Pos, Track int32
}

// commonMsg — сообщения, общие для окна и его прокручиваемой части.
func commonMsg(hwnd uintptr, msg uint32, wp, lp uintptr) (uintptr, bool) {
	switch msg {
	case WM_ERASEBKGND:
		return 1, true
	case WM_COMMAND:
		onCommand(int(wp&0xffff), int(wp>>16&0xffff))
		return 0, true
	case WM_DRAWITEM:
		di := (*drawItemStruct)(unsafe.Pointer(lp))
		if c := ui.byID[int(di.CtlID)]; c != nil {
			buffered(di.Hdc, di.Rc, func(g *canvas) { c.draw(g, di) })
		}
		return 1, true
	case WM_CTLCOLOREDIT, WM_CTLCOLORSTATIC:
		pSetTextColor.Call(wp, colorref(pal.text))
		pSetBkColor.Call(wp, colorref(pal.card))
		return ui.brush, true
	case WM_SETCURSOR:
		setHot(wp)
	}
	return 0, false
}

func viewProc(hwnd, msg, wp, lp uintptr) uintptr {
	if r, ok := commonMsg(hwnd, uint32(msg), wp, lp); ok {
		return r
	}
	switch uint32(msg) {
	case WM_PAINT:
		paintWindow(hwnd, ui.draws, ui.scroll)
		return 0
	case WM_MOUSEWHEEL:
		scrollTo(ui.scroll - wheelDelta(wp))
		return 0
	case WM_VSCROLL:
		onScroll(int(wp & 0xffff))
		return 0
	case WM_LBUTTONDOWN: // клик по рамке поля ввода
		x, y := int(int16(lp&0xffff)), int(int16(lp>>16&0xffff))+ui.scroll
		for _, c := range ui.ctls {
			if c.kind == kEdit && x >= s(c.x-10) && x < s(c.x+c.wd+10) && y >= s(c.y-6) && y < s(c.y+c.ht+6) {
				pSetFocus.Call(c.hwnd)
			}
		}
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

func onCommand(id, code int) {
	const (
		bnClicked, bnDblClk, bnSetFocus = 0, 5, 6
		enSetFocus, enKillFocus         = 0x100, 0x200
	)
	switch id {
	case 1: // Enter
		h, _, _ := pGetFocus.Call()
		for _, c := range ui.ctls {
			if c.hwnd == h && c.kind != kEdit {
				c.press()
				return
			}
		}
		for _, c := range ui.ctls {
			if c.kind == kPrimary {
				c.press()
				return
			}
		}
		return
	case 2: // Esc
		runOnUI(goBack)
		return
	}
	c := ui.byID[id]
	if c == nil || ui.building {
		return
	}
	if (c.kind == kEdit && code == enSetFocus) || (c.kind != kEdit && code == bnSetFocus) {
		ui.focusKey = c.key
	}
	if c.kind == kEdit {
		if code == enSetFocus || code == enKillFocus {
			pInvalidateRect.Call(app.view, 0, 0)
		}
		if code == enSetFocus {
			c.reveal()
		}
		return
	}
	switch {
	case code == bnClicked, code == bnDblClk && c.kind == kToggle:
		c.press()
	case code == bnSetFocus && ui.keyboard:
		c.reveal()
	}
}

// press откладывает действие: оно может удалить саму нажатую кнопку.
func (c *control) press() {
	if c.click != nil && !c.off {
		runOnUI(c.click)
	}
}

// reveal прокручивает окно так, чтобы элемент был виден.
func (c *control) reveal() {
	if c.footer {
		return
	}
	var r rect
	pGetClientRect.Call(app.view, uintptr(unsafe.Pointer(&r)))
	top, bottom := s(c.y-30), s(c.y+c.ht+12)
	if top < ui.scroll {
		scrollTo(top)
	} else if bottom > ui.scroll+int(r.Bottom) {
		scrollTo(bottom - int(r.Bottom))
	}
}

func wheelDelta(wp uintptr) int { return int(int16(wp>>16&0xffff)) * s(60) / 120 }

func scrollTo(pos int) {
	var r rect
	pGetClientRect.Call(app.view, uintptr(unsafe.Pointer(&r)))
	pos = max(0, min(pos, s(ui.height)-int(r.Bottom)))
	if pos != ui.scroll {
		ui.scroll = pos
		refresh()
	}
}

func onScroll(code int) {
	si := scrollInfo{Mask: 0x17} // SIF_ALL
	si.Size = uint32(unsafe.Sizeof(si))
	pGetScrollInfo.Call(app.view, 1, uintptr(unsafe.Pointer(&si)))
	switch code {
	case 0:
		scrollTo(ui.scroll - s(40))
	case 1:
		scrollTo(ui.scroll + s(40))
	case 2:
		scrollTo(ui.scroll - int(si.Page))
	case 3:
		scrollTo(ui.scroll + int(si.Page))
	case 4, 5: // перетаскивание
		scrollTo(int(si.Track))
	}
}

// setHot подсвечивает кнопку под курсором.
func setHot(h uintptr) {
	known := false
	for _, c := range ui.ctls {
		known = known || (c.hwnd == h && c.kind != kEdit)
	}
	if !known {
		h = 0
	}
	if h == ui.hot {
		return
	}
	old := ui.hot
	ui.hot = h
	for _, x := range []uintptr{old, h} {
		if x != 0 {
			pInvalidateRect.Call(x, 0, 0)
		}
	}
	if h != 0 {
		pSetTimer.Call(app.hwnd, timerHot, 100, 0)
	} else {
		pKillTimer.Call(app.hwnd, timerHot)
	}
}

// checkHot снимает подсветку, когда курсор ушёл за пределы окна.
func checkHot() {
	var pt point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	h, _, _ := pWindowFromPoint.Call(uintptr(uint32(pt.X)) | uintptr(uint32(pt.Y))<<32)
	setHot(h)
}

// ---------------- вид элементов ----------------

func (c *control) draw(g *canvas, di *drawItemStruct) {
	r := rect{0, 0, di.Rc.Right - di.Rc.Left, di.Rc.Bottom - di.Rc.Top}
	pressed, focused := di.State&1 != 0, di.State&0x10 != 0 // ODS_SELECTED, ODS_FOCUS
	hot := (ui.hot == c.hwnd || pressed) && !c.off
	text := pal.text
	if c.off {
		text = pal.muted
	}
	pad := func(left, right int) rect {
		return rect{r.Left + int32(s(left)), r.Top, r.Right - int32(s(right)), r.Bottom}
	}
	g.fill(r, c.bg)

	switch c.kind {
	case kButton:
		bg := pal.button
		if hot {
			bg = pal.hover
		}
		g.framed(r, s(4), bg, pal.track)
		g.text(r, c.text, fBody, text, dtCenter|dtVCenter|dtLine)
	case kPrimary:
		bg, fg := pal.accent, pal.onAccent
		if c.off {
			bg, fg = pal.track, pal.muted
		} else if hot {
			bg = mix(pal.accent, pal.bg, 12)
		}
		g.round(r, s(4), bg)
		g.text(r, c.text, fBody, fg, dtCenter|dtVCenter|dtLine)
	case kLink, kDanger:
		if hot {
			g.round(r, s(4), mix(c.bg, pal.text, 6))
		}
		fg := pal.accent
		if c.kind == kDanger {
			fg = pal.err
		}
		if c.off {
			fg = pal.muted
		}
		g.text(r, c.text, fBody, fg, dtCenter|dtVCenter|dtLine)
	case kToggle:
		if hot {
			g.round(r, s(4), mix(c.bg, pal.text, 4))
		}
		g.text(pad(10, 60), c.text, fBody, text, dtVCenter|dtLine)
		c.drawSwitch(g, r)
	case kSeg:
		f := fBody
		if c.on {
			f = fBold
			g.round(r, s(4), pal.segOn)
		} else if hot {
			g.round(r, s(4), mix(c.bg, pal.text, 6))
		}
		g.text(r, c.text, f, text, dtCenter|dtVCenter|dtLine)
	case kSelect:
		bg := pal.card
		if hot {
			bg = pal.hover
		}
		g.framed(r, s(4), bg, pal.line)
		under := pad(2, 2)
		under.Top = under.Bottom - 1
		g.fill(under, pal.muted)
		g.text(pad(10, 24), c.text, fBody, text, dtVCenter|dtLine)
		arrow := pad(0, 8)
		arrow.Left = arrow.Right - int32(s(16))
		g.text(arrow, "▾", fBody, pal.muted, dtCenter|dtVCenter|dtLine)
	case kDisk:
		if hot {
			g.round(r, s(4), mix(c.bg, pal.text, 4))
		}
		drawLetter(g, g.box(10, 11, 48, 48), c.disk)
		st, k := c.disk.state()
		line := func(y, ht int, t string, f fontID, col uint32) {
			b := g.box(72, y, 0, ht)
			b.Right = r.Right
			g.text(b, t, f, col, dtLine)
		}
		line(6, 20, c.disk.name(), fBold, pal.text)
		line(26, 20, st, fBody, stateColor(k))
		line(47, 18, diskSubtitle(c.disk), fSmall, pal.muted)
	}

	if focused && ui.keyboard {
		g.ring(r, pal.text)
	}
}

func (c *control) drawSwitch(g *canvas, r rect) {
	mid := (r.Top + r.Bottom) / 2
	sw := rect{r.Right - int32(s(50)), mid - int32(s(10)), r.Right - int32(s(10)), mid + int32(s(10))}
	knob, kc := int32(s(12)), pal.muted
	left := sw.Left + int32(s(4))
	if c.on {
		g.round(sw, s(10), pal.accent)
		left, kc = sw.Right-int32(s(4))-knob, pal.onAccent
	} else {
		g.framed(sw, s(10), c.bg, pal.muted)
	}
	g.round(rect{left, mid - knob/2, left + knob, mid - knob/2 + knob}, s(6), kc)
}

// ring — рамка фокуса.
func (g *canvas) ring(r rect, c uint32) {
	t := int32(max(1, s(2)))
	g.fill(rect{r.Left, r.Top, r.Right, r.Top + t}, c)
	g.fill(rect{r.Left, r.Bottom - t, r.Right, r.Bottom}, c)
	g.fill(rect{r.Left, r.Top, r.Left + t, r.Bottom}, c)
	g.fill(rect{r.Right - t, r.Top, r.Right, r.Bottom}, c)
}

// mix подмешивает к цвету a цвет b, percent — сколько процентов.
func mix(a, b uint32, percent uint32) uint32 {
	ch := func(shift uint32) uint32 {
		return ((a>>shift&0xff)*(100-percent) + (b>>shift&0xff)*percent) / 100 << shift
	}
	return ch(16) | ch(8) | ch(0)
}
