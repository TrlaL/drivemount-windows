//go:build windows

package main

// Движок подключения: rclone (SFTP / WebDAV) поверх драйвера WinFsp.
// Программа сама скачивает rclone и ставит WinFsp при первом подключении.

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Версии компонентов закреплены вместе с SHA-256. Чтобы обновить компонент,
// поменяй версию, адрес и сумму (rclone: downloads.rclone.org/<версия>/SHA256SUMS,
// WinFsp: поле digest у файла релиза на GitHub).
const (
	rcloneVersion = "v1.76.0"
	rcloneZipURL  = "https://downloads.rclone.org/" + rcloneVersion + "/rclone-" + rcloneVersion + "-windows-amd64.zip"
	rcloneZipSHA  = "8b4fd2737ade4e70c057ef4a49deb7cffe94b0fb9d7587c189d149823f21a1dc"

	winfspMsiURL = "https://github.com/winfsp/winfsp/releases/download/v2.2/winfsp-2.2.26323.msi"
	winfspMsiSHA = "36ce01f9eedbbe6842b7fb4bedc79d7d4f71983e8aceb6877b46a07b331c7e19"
)

func binDir() string { return filepath.Join(appDir(), "bin") }

// Версия в имени файла: после обновления программы скачается нужный rclone.
func rclonePath() string { return filepath.Join(binDir(), "rclone-"+rcloneVersion+".exe") }
func rcloneConf() string { return filepath.Join(appDir(), "rclone.conf") }

// logPath — лог rclone для диска с данным ID.
func logPath(id string) string { return filepath.Join(appDir(), "rclone-"+id+".log") }

func cacheDir() string {
	dir, err := os.UserCacheDir() // %LOCALAPPDATA%
	if err != nil {
		dir = appDir()
	}
	return filepath.Join(dir, appName, "cache")
}

// ---------------- зависимости ----------------

func winfspInstalled() bool {
	if dir := regGetString(HKEY_LOCAL_MACHINE, `SOFTWARE\WinFsp`, "InstallDir"); dir != "" {
		if _, err := os.Stat(filepath.Join(dir, "bin", "winfsp-x64.dll")); err == nil {
			return true
		}
	}
	pf := os.Getenv("ProgramFiles(x86)")
	if pf == "" {
		pf = `C:\Program Files (x86)`
	}
	_, err := os.Stat(filepath.Join(pf, "WinFsp", "bin", "winfsp-x64.dll"))
	return err == nil
}

func rcloneInstalled() bool {
	_, err := os.Stat(rclonePath())
	return err == nil
}

func depsReady() bool { return rcloneInstalled() && winfspInstalled() }

var dlClient = &http.Client{Timeout: 15 * time.Minute}

// download скачивает файл и проверяет его SHA-256.
func download(url, dst, sha string) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", appName)
	resp, err := dlClient.Do(req)
	if err != nil {
		return fmt.Errorf("не удалось скачать %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("не удалось скачать %s: %s", url, resp.Status)
	}
	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("загрузка прервалась: %v", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != sha {
		os.Remove(tmp)
		return fmt.Errorf("файл %s не прошёл проверку SHA-256 — он повреждён или подменён", filepath.Base(url))
	}
	return os.Rename(tmp, dst)
}

func installRclone(progress func(string)) error {
	progress("Скачиваю rclone…")
	if err := os.MkdirAll(binDir(), 0o700); err != nil {
		return err
	}
	zipPath := filepath.Join(os.TempDir(), "drivemount-rclone.zip")
	defer os.Remove(zipPath)
	if err := download(rcloneZipURL, zipPath, rcloneZipSHA); err != nil {
		return err
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("архив rclone повреждён: %v", err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), "/rclone.exe") {
			continue
		}
		src, err := f.Open()
		if err != nil {
			return err
		}
		tmp := rclonePath() + ".part"
		dst, err := os.Create(tmp)
		if err != nil {
			src.Close()
			return err
		}
		_, err = io.Copy(dst, src)
		src.Close()
		dst.Close()
		if err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, rclonePath()); err != nil {
			return err
		}
		removeOldRclone()
		return nil
	}
	return errors.New("в архиве rclone нет rclone.exe")
}

// removeOldRclone удаляет rclone, скачанный прежними версиями программы.
func removeOldRclone() {
	files, _ := filepath.Glob(filepath.Join(binDir(), "rclone*.exe"))
	for _, f := range files {
		if filepath.Base(f) != filepath.Base(rclonePath()) {
			_ = os.Remove(f)
		}
	}
}

func installWinFsp(progress func(string)) error {
	progress("Скачиваю драйвер WinFsp…")
	msi := filepath.Join(os.TempDir(), "drivemount-winfsp.msi")
	defer os.Remove(msi)
	if err := download(winfspMsiURL, msi, winfspMsiSHA); err != nil {
		return err
	}

	progress("Устанавливаю драйвер WinFsp — подтверди запрос администратора…")
	msiexec := filepath.Join(os.Getenv("SystemRoot"), "System32", "msiexec.exe")
	code, err := runElevated(msiexec, `/i "`+msi+`" /qn /norestart`)
	if err != nil {
		return err
	}
	if code != 0 && code != 3010 { // 3010 — нужна перезагрузка, но драйвер уже стоит
		return fmt.Errorf("установка WinFsp завершилась с кодом %d", code)
	}
	if !winfspInstalled() {
		return errors.New("WinFsp не установился")
	}
	return nil
}

var depsMu sync.Mutex // диски подключаются параллельно, а скачивать нужно один раз

// ensureDeps скачивает rclone и ставит WinFsp, если их ещё нет.
func ensureDeps(progress func(string)) error {
	depsMu.Lock()
	defer depsMu.Unlock()
	if !rcloneInstalled() {
		if err := installRclone(progress); err != nil {
			return err
		}
	}
	if !winfspInstalled() {
		if err := installWinFsp(progress); err != nil {
			return err
		}
	}
	if _, err := os.Stat(rcloneConf()); err != nil {
		_ = os.WriteFile(rcloneConf(), nil, 0o600)
	}
	return nil
}

// ---------------- запуск rclone ----------------

func rcloneCmd(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, rclonePath(), append(args, "--config", rcloneConf())...)
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return cmd
}

var netFlags = []string{"--contimeout", "10s", "--timeout", "30s", "--low-level-retries", "2", "--retries", "1"}

// obscureKey — общеизвестный ключ из исходников rclone (fs/config/obscure).
// Это не секрет: obscure лишь прячет пароль от случайного взгляда.
var obscureKey = []byte{
	0x9c, 0x93, 0x5b, 0x48, 0x73, 0x0a, 0x55, 0x4d,
	0x6b, 0xfd, 0x7c, 0x63, 0xc8, 0x86, 0xa9, 0x2b,
	0xd3, 0x90, 0x19, 0x8e, 0xb8, 0x12, 0x8a, 0xfb,
	0xf4, 0xde, 0x16, 0x2b, 0x8b, 0x95, 0xf6, 0x38,
}

// obscure кодирует пароль так, как rclone ожидает его в настройках.
// В отличие от «rclone obscure», результат для одного пароля всегда одинаковый:
// от него зависит имя папки кэша, и со случайным результатом rclone после
// переподключения не находил бы файлы, которые не успел отправить на сервер.
func obscure(pass string) (string, error) {
	block, err := aes.NewCipher(obscureKey)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(appName + ":" + pass))
	out := make([]byte, aes.BlockSize+len(pass))
	copy(out, sum[:aes.BlockSize])
	cipher.NewCTR(block, out[:aes.BlockSize]).XORKeyStream(out[aes.BlockSize:], []byte(pass))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

func (t *target) remote() string {
	if t.Type == "sftp" {
		return t.hostSection() + ":"
	}
	return ":webdav:"
}

func (t *target) env(obscuredPass string) []string {
	if t.Type == "sftp" {
		return []string{
			"RCLONE_SFTP_HOST=" + t.Host,
			"RCLONE_SFTP_PORT=" + t.Port,
			"RCLONE_SFTP_USER=" + t.User,
			"RCLONE_SFTP_PASS=" + obscuredPass,
		}
	}
	vendor := "other"
	if t.Type == "nextcloud" {
		vendor = "nextcloud"
	}
	return []string{
		"RCLONE_WEBDAV_URL=" + t.URL,
		"RCLONE_WEBDAV_VENDOR=" + vendor,
		"RCLONE_WEBDAV_USER=" + t.User,
		"RCLONE_WEBDAV_PASS=" + obscuredPass,
	}
}

// ---------------- ключ SFTP-сервера ----------------

// Для каждого SFTP-сервера в rclone.conf есть раздел, где rclone хранит ключ
// сервера (host_keys). Ключ запоминается при первом успешном входе; если потом
// он другой, rclone прерывает подключение до отправки пароля.
// Адрес, логин и пароль в этот файл не попадают.

// confMu: запоминая ключ, rclone перезаписывает rclone.conf целиком, поэтому
// параллельно с этим файл нельзя ни читать, ни менять.
var confMu sync.Mutex

func (t *target) hostSection() string {
	sum := sha256.Sum256([]byte(strings.ToLower(net.JoinHostPort(t.Host, t.Port))))
	return "sftp-" + hex.EncodeToString(sum[:8])
}

// hostKeyState: есть ли раздел сервера в rclone.conf и записан ли в нём ключ.
func (t *target) hostKeyState() (section, pinned bool, err error) {
	b, err := os.ReadFile(rcloneConf())
	if err != nil {
		return false, false, err
	}
	inside := false
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			inside = l == "["+t.hostSection()+"]"
			section = section || inside
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if inside && ok && strings.TrimSpace(k) == "host_keys" && strings.TrimSpace(v) != "" {
			pinned = true
		}
	}
	return section, pinned, nil
}

func (t *target) addHostSection() error {
	f, err := os.OpenFile(rcloneConf(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("\n[" + t.hostSection() + "]\ntype = sftp\n")
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// pinEnv — настройки для запоминания ключа: прежний ключ не учитывается и
// заменяется после успешного входа. Сертификаты SSH запомнить нельзя, поэтому
// просим у сервера обычный ключ.
var pinEnv = []string{
	"RCLONE_SFTP_PIN_HOST_KEY=true",
	"RCLONE_SFTP_HOST_KEYS=",
	"RCLONE_SFTP_HOST_KEY_ALGORITHMS=ssh-ed25519 ecdsa-sha2-nistp256 ecdsa-sha2-nistp384 ecdsa-sha2-nistp521 " +
		"rsa-sha2-512 rsa-sha2-256 ssh-rsa",
}

// hostKeyError — ключ сервера не совпал с запомненным.
type hostKeyError struct{ Old, New string } // отпечатки, могут быть пустыми

func (*hostKeyError) Error() string {
	return "ключ сервера изменился — подключение остановлено, пароль не отправлен"
}

var hostKeyRe = regexp.MustCompile(`with fingerprint (SHA256:[\w+/]+); pinned fingerprints for this algorithm: (SHA256:[\w+/]+)`)

func parseHostKeyError(out string) *hostKeyError {
	if m := hostKeyRe.FindStringSubmatch(out); m != nil {
		return &hostKeyError{New: m[1], Old: m[2]}
	}
	if strings.Contains(out, "host key mismatch") || strings.Contains(out, "no key is pinned for this algorithm") ||
		strings.Contains(out, "no common algorithm for host key") {
		return &hostKeyError{}
	}
	return nil
}

// refusedError — сервер не пускает: пароль не подходит или наш IP заблокирован.
// Повторять такие попытки сами нельзя: защита сервера (SFTPGo defender,
// fail2ban, Nextcloud brute-force) банит за них IP и продлевает бан, если
// заблокированный адрес продолжает стучаться.
type refusedError struct{ msg string }

func (e *refusedError) Error() string { return e.msg }

// explainError превращает вывод rclone в понятное сообщение.
func explainError(t *target, out string) error {
	if t != nil && t.Type == "sftp" {
		if e := parseHostKeyError(out); e != nil {
			return e
		}
	}
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "unable to authenticate"), strings.Contains(low, "401"),
		strings.Contains(low, "unauthorized"), strings.Contains(low, "auth failed"):
		if t != nil && t.Type == "nextcloud" {
			return &refusedError{"неверный логин или пароль (при 2FA нужен пароль приложения)"}
		}
		return &refusedError{"неверный логин или пароль"}
	case strings.Contains(low, "no such host"):
		return errors.New("сервер не найден — проверь адрес (DNS)")
	case strings.Contains(low, "connection refused"):
		return errors.New("сервер отклонил подключение — проверь адрес и порт")
	case strings.Contains(low, "x509"), strings.Contains(low, "certificate"):
		return errors.New("проблема с сертификатом сервера")
	case strings.Contains(low, "404"), strings.Contains(low, "directory not found"),
		strings.Contains(low, "object not found"):
		if t != nil && t.Type == "nextcloud" {
			return errors.New("путь не найден — логин должен быть user ID (Nextcloud → Файлы → Настройки → WebDAV)")
		}
		return errors.New("папка не найдена — проверь адрес")
	case strings.Contains(low, "timeout"), strings.Contains(low, "deadline exceeded"),
		strings.Contains(low, "network is unreachable"):
		return errors.New("сервер не отвечает — проверь интернет и адрес")
	case strings.Contains(low, "no common algorithm"):
		return errors.New("сервер и rclone не договорились о шифровании SSH — сервер слишком старый или настроен нестандартно")
	case strings.Contains(low, "handshake failed"), strings.Contains(low, "ssh_exchange_identification"):
		// TCP-соединение открылось, но сервер оборвал его до входа: на Windows
		// это "wsarecv: …принудительно разорвал…", "EOF" или "connection reset".
		return &refusedError{"сервер оборвал SSH-соединение до входа — проверь порт (там должен быть SFTP, а не HTTP/FTP); " +
			"если раньше работало, твой IP мог заблокировать сервер после неудачных входов (fail2ban, защита SFTPGo) — подожди или попроси админа"}
	case strings.Contains(low, "winfsp"), strings.Contains(low, "cgofuse"):
		return errors.New("драйвер WinFsp не работает — переустанови его или перезагрузи компьютер")
	case strings.Contains(low, "already in use"), strings.Contains(low, "mountpoint path already exists"):
		return errors.New("буква диска уже занята")
	}
	// последняя содержательная строка без даты и уровня
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" || strings.Contains(l, "NOTICE: Config file") {
			continue
		}
		if i := strings.Index(l, ": "); i > 0 && i < 40 {
			l = strings.TrimSpace(l[i+2:])
		}
		// причина у rclone в конце строки: убираем начало с именем раздела
		if _, rest, ok := strings.Cut(l, "NewFs: "); ok {
			l = rest
		}
		if r := []rune(l); len(r) > 200 {
			l = "…" + string(r[len(r)-200:])
		}
		return errors.New("ошибка rclone: " + l)
	}
	return errors.New("неизвестная ошибка rclone")
}

// testTarget проверяет адрес и логин: читает список папок в корне.
// Для SFTP при первом подключении (или при newKey) ещё и запоминает ключ сервера.
func testTarget(t *target, pass string, newKey bool) error {
	ob, err := obscure(pass)
	if err != nil {
		return err
	}
	env := t.env(ob)
	pin := false
	if t.Type == "sftp" {
		confMu.Lock()
		unlock := sync.OnceFunc(confMu.Unlock)
		defer unlock()
		section, pinned, err := t.hostKeyState()
		if err == nil && !section {
			err = t.addHostSection()
		}
		if err != nil {
			return fmt.Errorf("не удалось открыть rclone.conf: %v", err)
		}
		if pin = newKey || !pinned; pin {
			env = append(env, pinEnv...)
		} else {
			unlock()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	args := append([]string{"lsf", t.remote(), "--max-depth", "1", "--dirs-only"}, netFlags...)
	cmd := rcloneCmd(ctx, env, args...)
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.New("сервер не ответил за 45 секунд")
		}
		err := explainError(t, stderr.String())
		var hk *hostKeyError
		if pin && errors.As(err, &hk) { // сравнивать было не с чем
			return errors.New("сервер не предложил подходящий ключ SSH")
		}
		return err
	}
	if pin {
		if _, pinned, err := t.hostKeyState(); err != nil || !pinned {
			return errors.New("не удалось запомнить ключ сервера")
		}
	}
	return nil
}

type usage struct{ Total, Used, Free int64 }

// aboutTarget узнаёт у сервера объём и занятое место (для SFTPGo — квоту пользователя).
func aboutTarget(t *target, obscuredPass string) (*usage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	args := append([]string{"about", t.remote(), "--json"}, netFlags...)
	out, err := rcloneCmd(ctx, t.env(obscuredPass), args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return nil, explainError(t, string(ee.Stderr))
		}
		return nil, err
	}
	var a struct {
		Total *int64 `json:"total"`
		Used  *int64 `json:"used"`
		Free  *int64 `json:"free"`
	}
	if err := json.Unmarshal(out, &a); err != nil || (a.Total == nil && a.Free == nil) {
		return nil, errors.New("сервер не сообщает объём")
	}
	u := &usage{}
	if a.Used != nil {
		u.Used = *a.Used
	}
	if a.Free != nil {
		u.Free = *a.Free
	}
	if a.Total != nil {
		u.Total = *a.Total
	} else {
		u.Total = u.Used + u.Free
	}
	return u, nil
}

func reachable(host, port string) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 5*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// ---------------- монтирование ----------------

// Все запущенные rclone привязаны к job object: если программа закроется
// или упадёт, Windows сама завершит их и диск не останется «висеть».
var (
	jobOnce   sync.Once
	jobHandle uintptr
)

func killOnExitJob() uintptr {
	jobOnce.Do(func() {
		h, _, _ := pCreateJobObjectW.Call(0, 0)
		if h == 0 {
			return
		}
		var info jobExtendedLimit
		info.Basic.LimitFlags = 0x2000 // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		r, _, _ := pSetInformationJob.Call(h, 9, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
		if r != 0 {
			jobHandle = h
		}
	})
	return jobHandle
}

func attachToJob(pid int) {
	job := killOnExitJob()
	if job == 0 {
		return
	}
	ph, _, _ := pOpenProcess.Call(0x0100|0x0001, 0, uintptr(pid)) // PROCESS_SET_QUOTA | PROCESS_TERMINATE
	if ph == 0 {
		return
	}
	pAssignProcessToJob.Call(job, ph)
	pCloseHandle.Call(ph)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// shareName — имя диска для UNC-пути \\DriveMount\<имя>.
func shareName(label string) string {
	s := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`\/:*?"<>|`, r) || r < 32 {
			return -1
		}
		return r
	}, strings.TrimSpace(label))
	if s == "" {
		s = "Disk"
	}
	return s
}

// setExplorerLabel задаёт имя диска, которое показывает Проводник.
func setExplorerLabel(share, label string) {
	if label == "" {
		return
	}
	_ = regSetString(HKEY_CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Explorer\MountPoints2\##`+appName+`#`+share,
		"_LabelFromReg", label)
	pSHChangeNotify.Call(0x08000000, 0x1000, 0, 0) // SHCNE_ASSOCCHANGED
}

type mountProc struct {
	cmd            *exec.Cmd
	log            string
	rcAddr         string
	rcUser, rcPass string
	done           chan struct{}
}

func lastLogError(t *target, log string) error {
	b, err := os.ReadFile(log)
	if err != nil || len(b) == 0 {
		return errors.New("rclone завершился без объяснений")
	}
	if len(b) > 8192 {
		b = b[len(b)-8192:]
	}
	var bad []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "ERROR") || strings.Contains(l, "CRITICAL") || strings.Contains(l, "Fatal") {
			bad = append(bad, l)
		}
	}
	if len(bad) == 0 {
		return explainError(t, string(b))
	}
	return explainError(t, strings.Join(bad, "\n"))
}

// startMount запускает rclone mount и ждёт, пока диск появится в системе.
// share — имя для UNC-пути, у каждого диска своё; label — имя в Проводнике.
func startMount(t *target, obscuredPass, id, letter, share, label string) (*mountProc, error) {
	if t.Type == "sftp" { // без записанного ключа rclone не проверял бы сервер
		confMu.Lock()
		_, pinned, err := t.hostKeyState()
		confMu.Unlock()
		if err != nil || !pinned {
			return nil, errors.New("ключ сервера не сохранён — подключись ещё раз")
		}
	}
	if err := os.MkdirAll(cacheDir(), 0o700); err != nil {
		return nil, err
	}
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	m := &mountProc{
		log:    logPath(id),
		rcAddr: fmt.Sprintf("127.0.0.1:%d", port),
		rcUser: randomHex(8),
		rcPass: randomHex(16),
		done:   make(chan struct{}),
	}
	// в логе только этот запуск, прошлый лог — в .old
	if err := os.Rename(m.log, m.log+".old"); err != nil {
		_ = os.Remove(m.log)
	}

	args := []string{
		"mount", t.remote(), letter + ":",
		"--network-mode", "--volname", `\\` + appName + `\` + share,
		"--vfs-cache-mode", "full",
		"--vfs-cache-max-size", "10G",
		"--vfs-cache-max-age", "24h",
		"--cache-dir", cacheDir(),
		"--dir-cache-time", "30s",
		"--contimeout", "15s", "--timeout", "1m",
		"--log-file", m.log, "--log-level", "NOTICE",
		"--rc", "--rc-addr", m.rcAddr,
	}
	env := append(t.env(obscuredPass), "RCLONE_RC_USER="+m.rcUser, "RCLONE_RC_PASS="+m.rcPass)
	cmd := rcloneCmd(context.Background(), env, args...)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("rclone не запустился: %v", err)
	}
	attachToJob(cmd.Process.Pid)
	m.cmd = cmd
	go func() {
		_ = cmd.Wait()
		close(m.done)
	}()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-m.done:
			return nil, lastLogError(t, m.log)
		default:
		}
		if driveExists(letter) {
			setExplorerLabel(share, label)
			return m, nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	m.kill()
	e := lastLogError(t, m.log)
	return nil, fmt.Errorf("диск не появился за 30 секунд (%v)", e)
}

func (m *mountProc) running() bool {
	select {
	case <-m.done:
		return false
	default:
		return true
	}
}

func (m *mountProc) rc(method string, in map[string]any, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+m.rcAddr+"/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth(m.rcUser, m.rcPass)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("rc %s: %s", method, resp.Status)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// queueItem — файл в очереди rclone на отправку.
type queueItem struct {
	Name      string  `json:"name"`
	ID        int64   `json:"id"`
	Expiry    float64 `json:"expiry"` // через сколько секунд начнётся (следующая) попытка
	Tries     int     `json:"tries"`
	Uploading bool    `json:"uploading"`
}

// pendingUploads — сколько файлов из кэша ещё не догружено на сервер.
// Старые версии rclone не умеют vfs/queue: тогда известно только количество.
func (m *mountProc) pendingUploads() (int, []queueItem, error) {
	var q struct {
		Queue []queueItem `json:"queue"`
	}
	if err := m.rc("vfs/queue", map[string]any{}, &q); err == nil {
		return len(q.Queue), q.Queue, nil
	}
	var st struct {
		DiskCache struct {
			InProgress int `json:"uploadsInProgress"`
			Queued     int `json:"uploadsQueued"`
		} `json:"diskCache"`
	}
	if err := m.rc("vfs/stats", map[string]any{}, &st); err != nil {
		return 0, nil, err
	}
	return st.DiskCache.InProgress + st.DiskCache.Queued, nil, nil
}

const uploadAttempts = 2 // сколько новых попыток дать файлу при отключении

// pushUploads просит rclone отправить файлы сейчас: после ошибок он делает паузы
// до 5 минут и повторяет бесконечно. Возвращает true, если грузить больше нечего:
// у всех оставшихся файлов новые попытки тоже не удались.
// base — число попыток у каждого файла на начало ожидания.
func (m *mountProc) pushUploads(items []queueItem, base map[int64]int) bool {
	allFailed := len(items) > 0
	for _, it := range items {
		if _, ok := base[it.ID]; !ok {
			base[it.ID] = it.Tries
		}
		if !it.Uploading && it.Tries >= base[it.ID]+uploadAttempts {
			continue
		}
		allFailed = false
		if !it.Uploading && it.Expiry > 0 {
			_ = m.rc("vfs/queue-set-expiry", map[string]any{"id": it.ID, "expiry": -1}, nil)
		}
	}
	return allFailed
}

// uploadError ищет в логе, почему файл не загрузился.
func (m *mountProc) uploadError(name string) string {
	b, err := os.ReadFile(m.log)
	if err != nil {
		return ""
	}
	lines := strings.Split(string(b), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		_, rest, ok := strings.Cut(lines[i], name+": vfs cache: failed to upload")
		if !ok {
			continue
		}
		if _, reason, ok := strings.Cut(rest, "will retry in "); ok {
			if _, reason, ok = strings.Cut(reason, ": "); ok {
				return strings.TrimSpace(strings.TrimPrefix(reason, "vfs cache: failed to transfer file from cache to remote: "))
			}
		}
	}
	return ""
}

// stuckInfo — файлы, которые не удаётся отправить на сервер.
type stuckInfo struct {
	Count  int
	Name   string // один из файлов
	Reason string // ошибка rclone
}

// failedUploads — файлы, отправка которых уже срывалась. nil — таких нет.
func (m *mountProc) failedUploads() *stuckInfo {
	_, items, err := m.pendingUploads()
	if err != nil {
		return nil
	}
	var info *stuckInfo
	for _, it := range items {
		if it.Tries == 0 || (it.Uploading && it.Tries == 1) {
			continue
		}
		reason := m.uploadError(it.Name)
		if reason == "" {
			continue
		}
		if info == nil {
			info = &stuckInfo{Name: it.Name, Reason: reason}
		}
		info.Count++
	}
	return info
}

// retryUploads просит отправить все ожидающие файлы прямо сейчас.
func (m *mountProc) retryUploads() {
	if _, items, err := m.pendingUploads(); err == nil {
		m.pushUploads(items, map[int64]int{})
	}
}

type stopAnswer int

const (
	answerKeep  stopAnswer = iota // оставить диск подключённым
	answerWait                    // попробовать ещё
	answerForce                   // отключить, не дожидаясь
)

// stop отключает диск, дождавшись загрузки файлов. Ожидание можно прервать
// через answers. report вызывается, когда файлы не грузятся (info) или когда
// ожидание затянулось (nil). Возвращает false, если диск остался подключён.
func (m *mountProc) stop(answers <-chan stopAnswer, progress func(pending int), report func(*stuckInfo)) bool {
	base := map[int64]int{}
	stuck, slow := false, false
	started := time.Now()
wait:
	for m.running() {
		n, items, err := m.pendingUploads()
		if err == nil && n == 0 {
			break
		}
		if err == nil {
			progress(n)
		}
		if !stuck && m.pushUploads(items, base) {
			stuck = true
			info := &stuckInfo{Count: n, Name: items[0].Name}
			for _, it := range items {
				if r := m.uploadError(it.Name); r != "" {
					info.Name, info.Reason = it.Name, r
					break
				}
			}
			report(info)
		}
		if !slow && !stuck && time.Since(started) > time.Minute {
			slow = true
			report(nil)
		}
		select {
		case a := <-answers:
			switch a {
			case answerForce:
				break wait
			case answerKeep:
				return !m.running()
			}
			base, stuck = map[int64]int{}, false
		case <-time.After(time.Second):
		}
	}
	m.quit()
	return true
}

// quit завершает rclone: файлы, которые не успели загрузиться, остаются в
// кэше и отправятся при следующем подключении.
func (m *mountProc) quit() {
	_ = m.rc("core/quit", map[string]any{}, nil)
	select {
	case <-m.done:
	case <-time.After(15 * time.Second):
		m.kill()
	}
}

// refusal читает новые строки лога (с *off) и ищет отказ сервера: неверный
// пароль или разрыв соединения до входа. Пока диск подключён, rclone на каждое
// обращение Проводника заново подключается к серверу, и с неверным паролем
// быстро набирает столько неудачных входов, что сервер блокирует IP.
func (m *mountProc) refusal(t *target, off *int64) error {
	f, err := os.Open(m.log)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(*off, io.SeekStart); err != nil {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil
	}
	end := bytes.LastIndexByte(b, '\n')
	if end < 0 {
		return nil
	}
	*off += int64(end + 1)
	for _, l := range strings.Split(string(b[:end]), "\n") {
		low := strings.ToLower(l)
		ssh := strings.Contains(low, "couldn't connect ssh") &&
			(strings.Contains(low, "unable to authenticate") ||
				strings.Contains(low, "handshake failed") && !strings.Contains(low, "timeout"))
		if ssh || strings.Contains(low, "401 unauthorized") {
			var re *refusedError
			if err := explainError(t, l); errors.As(err, &re) {
				return err
			}
		}
	}
	return nil
}

func (m *mountProc) kill() {
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
	}
	select {
	case <-m.done:
	case <-time.After(5 * time.Second):
	}
}
