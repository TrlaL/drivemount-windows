//go:build windows

package main

// Диски: состояние, подключение, отключение, наблюдение.
// Поля disk читаются и меняются только в потоке окна; фоновые
// горутины передают результат через runOnUI.

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unsafe"
)

type disk struct {
	cfg      *DiskConfig
	pass     string
	share    string // имя в UNC-пути, пока диск подключён или подключается
	mount    *mountProc
	tgt      *target
	obscured string
	usage    *usage

	want        bool // должен быть подключён: переподключать при обрыве
	everMounted bool
	online      bool
	checking    bool
	ticks       int
	fails       int       // неудачных подключений подряд
	nextTry     time.Time // раньше этого переподключаться не пробовать
	refusedBy   error     // почему диск отключён программой: сервер перестал пускать

	busy     bool   // подключается или отключается
	stopping bool   // именно отключается
	status   string // что происходит, пока busy
	err      string // почему не подключён
	balloon  string // последняя показанная ошибка, чтобы не повторяться

	problem *stuckInfo // файлы, которые не загружаются
	answers chan stopAnswer
}

const (
	stNeutral = iota
	stOK
	stErr
	stBusy
)

func (d *disk) name() string {
	if d.cfg.Label != "" {
		return d.cfg.Label
	}
	return "Облако"
}

// state — короткое состояние для списка, карточки и трея.
func (d *disk) state() (string, int) {
	switch {
	case d.problem != nil:
		return fmt.Sprintf("Не загружено файлов: %d", d.problem.Count), stErr
	case d.busy:
		return d.status, stBusy
	case d.mount != nil && d.online:
		return "Подключено", stOK
	case d.mount != nil:
		return "Нет связи с сервером", stErr
	case d.err != "":
		return "Не подключён", stErr
	}
	return "Отключено", stNeutral
}

func (d *disk) serverLine() string {
	title := ""
	for _, st := range serverTypes {
		if st.id == d.cfg.ServerType {
			title = st.title
		}
	}
	addr := strings.TrimPrefix(strings.TrimPrefix(d.cfg.URL, "https://"), "http://")
	return title + " · " + addr
}

func (d *disk) open() {
	shellOpen(d.cfg.Letter + `:\`)
}

// uniqueShare подбирает имя для UNC-пути: у двух дисков оно не должно совпадать.
func (d *disk) uniqueShare() string {
	name := shareName(d.cfg.Label)
	for _, o := range app.disks {
		if o != d && strings.EqualFold(o.share, name) {
			return name + " (" + d.cfg.Letter + ")"
		}
	}
	return name
}

func (d *disk) setStatus(text string) {
	runOnUI(func() {
		d.status = text
		refresh()
	})
}

// connect подключает диск. silent — автозапуск и переподключение: без вопросов.
// verified — адрес и пароль только что проверены в форме.
func (d *disk) connect(silent, verified bool) {
	if d.busy || d.mount != nil || app.exiting {
		return
	}
	d.want = true
	if d.pass == "" {
		d.err = "Введи пароль, чтобы подключить диск"
		if silent {
			d.notifyError(d.err)
			refresh()
		} else {
			openForm(d)
			showMain()
		}
		return
	}
	if silent && !depsReady() {
		d.err = "Нажми «Подключить» — нужно один раз скачать компоненты"
		refresh()
		showMain()
		return
	}
	c := *d.cfg
	pass := d.pass
	t, err := parseTarget(c.ServerType, c.URL, c.User)
	if err != nil {
		d.err = err.Error()
		refresh()
		return
	}
	d.busy, d.err, d.status = true, "", "Подключаю…"
	d.share = d.uniqueShare()
	share := d.share
	refresh()

	go func() {
		err := ensureDeps(d.setStatus)
		if err == nil && !verified {
			d.setStatus("Проверяю подключение…")
			err = checkTarget(t, pass, !silent)
		}
		var ob string
		if err == nil {
			ob, err = obscure(pass)
		}
		if err == nil {
			d.setStatus("Подключаю диск…")
			removeWindowsMapping(c.Letter) // подключение, оставшееся от WebDAV Mount
			// после отключения Windows освобождает букву не мгновенно
			for i := 0; i < 20 && driveExists(c.Letter); i++ {
				time.Sleep(250 * time.Millisecond)
			}
			if driveExists(c.Letter) {
				err = fmt.Errorf("буква %s: уже занята другим диском", c.Letter)
			}
		}
		var m *mountProc
		if err == nil {
			m, err = startMount(t, ob, c.ID, c.Letter, share, c.Label)
		}
		var u *usage
		if err == nil {
			u, _ = aboutTarget(t, ob)
		}
		runOnUI(func() { d.connected(m, t, ob, u, err, silent) })
	}()
}

func (d *disk) connected(m *mountProc, t *target, ob string, u *usage, err error, silent bool) {
	d.busy = false
	if err == nil && app.exiting {
		go m.kill()
		d.share = ""
		refresh()
		return
	}
	if err != nil {
		d.share = ""
		d.err = err.Error()
		var hk *hostKeyError
		var re *refusedError
		if errors.As(err, &hk) || errors.As(err, &re) {
			d.want = false // повторять бесполезно, а сервер заблокирует IP
		}
		// пауза перед следующей попыткой: 20 с, 40 с, 80 с… до 15 минут
		d.fails++
		delay := 15 * time.Minute
		if d.fails <= 6 {
			delay = min(delay, timerSeconds*time.Second<<(d.fails-1))
		}
		d.nextTry = time.Now().Add(delay)
		if silent {
			d.notifyError(d.err)
		}
		refresh()
		return
	}
	d.mount, d.tgt, d.obscured, d.usage = m, t, ob, u
	d.online, d.everMounted = true, true
	d.ticks, d.balloon, d.problem = 0, "", nil
	d.fails, d.nextTry = 0, time.Time{}
	go func() {
		<-m.done
		runOnUI(func() { d.died(m) })
	}()
	go func() { // следим, не перестал ли сервер нас пускать
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		var off int64
		for {
			select {
			case <-m.done:
				return
			case <-tk.C:
			}
			if err := m.refusal(t, &off); err != nil {
				runOnUI(func() { d.refused(m, err) })
				return
			}
		}
	}()
	refresh()
	if silent {
		balloon(d.name(), "Диск "+d.cfg.Letter+": подключён", false)
	} else {
		d.open()
	}
}

func (d *disk) notifyError(text string) {
	if d.balloon != text {
		d.balloon = text
		balloon(d.name()+": диск не подключён", text, true)
	}
}

// refused — сервер перестал пускать подключённый диск (сменили пароль, забанили
// IP). Отключаем диск сразу и сами больше не переподключаемся: каждая попытка
// для сервера — ещё один неудачный вход.
func (d *disk) refused(m *mountProc, err error) {
	if d.mount != m || d.stopping {
		return
	}
	d.want, d.refusedBy = false, err
	d.notifyError(err.Error())
	go m.quit() // дальше died() покажет причину
}

// died — rclone завершился сам (обрыв, ошибка).
func (d *disk) died(m *mountProc) {
	if d.mount != m || d.stopping {
		return
	}
	d.unmounted()
	reason := d.refusedBy
	if reason == nil {
		reason = lastLogError(d.tgt, m.log)
	}
	d.refusedBy = nil
	d.err = "Диск отключился: " + reason.Error()
	refresh()
	exitIfDone()
}

func (d *disk) unmounted() {
	d.mount, d.usage, d.problem, d.share = nil, nil, nil, ""
}

// stop отключает диск, дождавшись загрузки файлов, и вызывает then.
func (d *disk) stop(then func(stopped bool)) {
	if d.busy {
		return
	}
	m := d.mount
	if m == nil {
		then(true)
		return
	}
	answers := make(chan stopAnswer, 1)
	d.busy, d.stopping, d.status, d.problem, d.answers = true, true, "Отключаю…", nil, answers
	refresh()
	go func() {
		stopped := m.stop(answers,
			func(n int) { d.setStatus(fmt.Sprintf("Догружаю файлы: осталось %d", n)) },
			func(info *stuckInfo) {
				runOnUI(func() {
					d.problem = info
					showDisk(d)
				})
			})
		runOnUI(func() {
			d.busy, d.stopping, d.answers = false, false, nil
			if stopped || !m.running() {
				stopped = true
				d.unmounted()
			} else {
				app.exiting = false
			}
			then(stopped)
			refresh()
			exitIfDone()
		})
	}()
}

// answer отвечает ожидающему отключению.
func (d *disk) answer(a stopAnswer) {
	if d.answers == nil {
		return
	}
	select {
	case d.answers <- a:
	default:
		return
	}
	d.problem = nil
	switch a {
	case answerForce:
		d.status = "Отключаю…"
	case answerWait:
		d.status = "Пробую ещё раз…"
	case answerKeep:
		d.status = "Отменяю отключение…"
	}
	refresh()
}

func (d *disk) disconnect() {
	d.stop(func(stopped bool) {
		if stopped {
			d.want, d.err = false, ""
		}
	})
}

// retry повторяет загрузку файлов, не отключая диск.
func (d *disk) retry() {
	m := d.mount
	if m == nil {
		return
	}
	d.problem = nil
	refresh()
	go func() {
		m.retryUploads()
		time.Sleep(5 * time.Second)
		p := m.failedUploads()
		runOnUI(func() {
			if d.mount == m && !d.busy {
				d.problem = p
				refresh()
			}
		})
	}()
}

func (d *disk) remove() {
	if d.busy || askBox(app.hwnd, "Удалить диск «"+d.name()+"» из программы?\n\nФайлы на сервере останутся.",
		appName, MB_YESNO) != IDYES {
		return
	}
	d.stop(func(stopped bool) {
		if !stopped {
			return
		}
		d.want = false
		deletePassword(d.cfg)
		_ = os.Remove(logPath(d.cfg.ID))
		_ = os.Remove(logPath(d.cfg.ID) + ".old")
		disks, cfgs := []*disk{}, []*DiskConfig{}
		for _, o := range app.disks {
			if o != d {
				disks = append(disks, o)
				cfgs = append(cfgs, o.cfg)
			}
		}
		app.disks, app.cfg.Disks = disks, cfgs
		saveConfig()
		goTo(pageList, nil)
	})
}

// tick вызывается раз в timerSeconds секунд.
func (d *disk) tick() {
	if d.busy || d.checking {
		return
	}
	m := d.mount
	if m == nil {
		if d.want && (d.cfg.Reconnect || !d.everMounted) && d.pass != "" && depsReady() &&
			time.Now().After(d.nextTry) {
			d.connect(true, false)
		}
		return
	}
	d.ticks++
	d.checking = true
	t, ob := d.tgt, d.obscured
	about := d.ticks%aboutEvery == 0 || !d.online
	go func() {
		ok := reachable(t.Host, t.Port)
		var u *usage
		var aboutErr error
		if ok && about {
			u, aboutErr = aboutTarget(t, ob)
		}
		p := m.failedUploads()
		runOnUI(func() {
			d.checking = false
			if d.mount != m || d.busy {
				return
			}
			var re *refusedError
			if errors.As(aboutErr, &re) {
				d.refused(m, aboutErr)
				return
			}
			switch {
			case !ok && d.online:
				balloon(d.name()+": нет связи", "Сервер "+t.Host+" не отвечает", true)
			case ok && !d.online:
				balloon(d.name(), "Связь с сервером восстановлена", false)
			case ok && p != nil && d.problem == nil:
				balloon(d.name()+": файл не загружен", p.Name+"\n"+explainUpload(p.Reason), true)
			}
			d.online, d.problem = ok, p
			if u != nil {
				d.usage = u
			}
			refresh()
		})
	}()
}

// explainUpload — понятная причина, по которой файл не загрузился.
func explainUpload(reason string) string {
	low := strings.ToLower(reason)
	switch {
	case reason == "":
		return "Сервер не принял файл"
	case strings.Contains(low, "setmodtime"):
		return "Сервер не даёт изменить дату файла (" + reason + ")"
	case strings.Contains(low, "permission denied"), strings.Contains(low, "403"):
		return "Нет прав на запись (" + reason + ")"
	case strings.Contains(low, "quota"), strings.Contains(low, "507"), strings.Contains(low, "no space"):
		return "На сервере закончилось место (" + reason + ")"
	}
	return reason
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

func saveConfig() {
	if err := app.cfg.save(); err != nil {
		balloon("Настройки не сохранены", err.Error(), true)
	}
	setAutostart(app.cfg.Autostart && len(app.cfg.Disks) > 0)
}

func shellOpen(path string) {
	pShellExecuteW.Call(0, uintptr(unsafe.Pointer(w("open"))), uintptr(unsafe.Pointer(w(path))), 0, 0, SW_SHOWNORMAL)
}

// ---------------- форма подключения ----------------

type formValues struct {
	typ, url, user, pass, letter, label string
	savePass                            bool
}

// validate проверяет форму; d — редактируемый диск или nil для нового.
func (v *formValues) validate(d *disk) (*target, error) {
	if v.url == "" || v.user == "" || v.pass == "" || v.letter == "" {
		return nil, errors.New("заполни адрес, логин, пароль и букву диска")
	}
	t, err := parseTarget(v.typ, v.url, v.user)
	if err != nil {
		return nil, err
	}
	for _, o := range app.disks {
		if o == d {
			continue
		}
		if o.cfg.Letter == v.letter {
			return nil, fmt.Errorf("буква %s: уже у диска «%s»", v.letter, o.name())
		}
		// У одинаковых подключений был бы общий кэш, а два rclone его испортят.
		ot, err := parseTarget(o.cfg.ServerType, o.cfg.URL, o.cfg.User)
		if err == nil && ot.Type == t.Type && strings.EqualFold(ot.Host, t.Host) && ot.Port == t.Port &&
			strings.EqualFold(ot.URL, t.URL) && ot.User == t.User {
			return nil, fmt.Errorf("такое подключение уже есть: диск «%s»", o.name())
		}
	}
	return t, nil
}

// needsReconnect: изменилось то, что нельзя применить к подключённому диску.
func (v *formValues) needsReconnect(d *disk) bool {
	c := d.cfg
	return v.typ != c.ServerType || v.url != c.URL || v.user != c.User || v.letter != c.Letter || v.pass != d.pass
}

func (v *formValues) saveTo(d *disk) {
	c := d.cfg
	c.ServerType, c.URL, c.User, c.Letter, c.Label, c.SavePass = v.typ, v.url, v.user, v.letter, v.label, v.savePass
	d.pass = v.pass
	if c.SavePass {
		savePassword(c, v.pass)
	} else {
		deletePassword(c)
	}
	saveConfig()
}

// apply сохраняет проверенную форму и подключает диск.
func (v *formValues) apply(d *disk) {
	if d == nil {
		d = &disk{cfg: &DiskConfig{ID: randomHex(6), AutoConnect: true, Reconnect: true}}
		app.disks = append(app.disks, d)
		app.cfg.Disks = append(app.cfg.Disks, d.cfg)
	}
	goTo(pageDisk, d)
	d.stop(func(stopped bool) {
		if stopped {
			v.saveTo(d)
			d.connect(false, true)
		}
	})
}

// formatSize показывает объём так же, как Проводник (двоичные ГБ).
func formatSize(b int64) string {
	const gb = 1 << 30
	const mb = 1 << 20
	if b >= gb {
		return strings.Replace(fmt.Sprintf("%.1f ГБ", float64(b)/gb), ".", ",", 1)
	}
	return fmt.Sprintf("%d МБ", b/mb)
}
