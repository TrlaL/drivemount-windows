//go:build windows

package main

// Движок подключения: rclone (SFTP / WebDAV) поверх драйвера WinFsp.
// Программа сама скачивает rclone и ставит WinFsp при первом подключении.

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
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
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	rcloneZipURL     = "https://downloads.rclone.org/rclone-current-windows-amd64.zip"
	winfspReleaseAPI = "https://api.github.com/repos/winfsp/winfsp/releases/latest"
)

func binDir() string     { return filepath.Join(appDir(), "bin") }
func rclonePath() string { return filepath.Join(binDir(), "rclone.exe") }
func rcloneConf() string { return filepath.Join(appDir(), "rclone.conf") }
func logPath() string    { return filepath.Join(appDir(), "rclone.log") }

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

func download(url, dst string) error {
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
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("загрузка прервалась: %v", err)
	}
	if err := f.Close(); err != nil {
		return err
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
	if err := download(rcloneZipURL, zipPath); err != nil {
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
		return os.Rename(tmp, rclonePath())
	}
	return errors.New("в архиве rclone нет rclone.exe")
}

func installWinFsp(progress func(string)) error {
	progress("Скачиваю драйвер WinFsp…")
	req, _ := http.NewRequest(http.MethodGet, winfspReleaseAPI, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", appName)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("не удалось узнать последнюю версию WinFsp: %v", err)
	}
	var rel struct {
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	err = json.NewDecoder(resp.Body).Decode(&rel)
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("не удалось узнать последнюю версию WinFsp: %v", err)
	}
	msiURL := ""
	for _, a := range rel.Assets {
		if strings.HasSuffix(strings.ToLower(a.Name), ".msi") {
			msiURL = a.URL
			break
		}
	}
	if msiURL == "" {
		return errors.New("установщик WinFsp не найден на GitHub")
	}
	msi := filepath.Join(os.TempDir(), "drivemount-winfsp.msi")
	defer os.Remove(msi)
	if err := download(msiURL, msi); err != nil {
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

// ensureDeps скачивает rclone и ставит WinFsp, если их ещё нет.
func ensureDeps(progress func(string)) error {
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

// obscure шифрует пароль так, как rclone ожидает его в настройках.
func obscure(pass string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := rcloneCmd(ctx, nil, "obscure", "-")
	cmd.Stdin = strings.NewReader(pass)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("rclone не запустился: %v", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (t *target) remote() string {
	if t.Type == "sftp" {
		return ":sftp:"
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

// explainError превращает вывод rclone в понятное сообщение.
func explainError(t *target, out string) error {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "unable to authenticate"), strings.Contains(low, "401"),
		strings.Contains(low, "unauthorized"), strings.Contains(low, "auth failed"):
		if t != nil && t.Type == "nextcloud" {
			return errors.New("неверный логин или пароль (при 2FA нужен пароль приложения)")
		}
		return errors.New("неверный логин или пароль")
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
		if len(l) > 160 {
			l = l[:160] + "…"
		}
		return errors.New("ошибка rclone: " + l)
	}
	return errors.New("неизвестная ошибка rclone")
}

// testTarget проверяет адрес и логин: читает список папок в корне.
func testTarget(t *target, pass string) error {
	ob, err := obscure(pass)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	args := append([]string{"lsf", t.remote(), "--max-depth", "1", "--dirs-only"}, netFlags...)
	cmd := rcloneCmd(ctx, t.env(ob), args...)
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.New("сервер не ответил за 45 секунд")
		}
		return explainError(t, stderr.String())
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
	letter         string
	rcAddr         string
	rcUser, rcPass string
	done           chan struct{}
	stopping       bool
}

func lastLogError(t *target) error {
	b, err := os.ReadFile(logPath())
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
func startMount(t *target, obscuredPass, letter, label string) (*mountProc, error) {
	if err := os.MkdirAll(cacheDir(), 0o700); err != nil {
		return nil, err
	}
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	m := &mountProc{
		letter: letter,
		rcAddr: fmt.Sprintf("127.0.0.1:%d", port),
		rcUser: randomHex(8),
		rcPass: randomHex(16),
		done:   make(chan struct{}),
	}
	share := shareName(label)
	_ = os.Remove(logPath()) // в логе только этот запуск

	args := []string{
		"mount", t.remote(), letter + ":",
		"--network-mode", "--volname", `\\` + appName + `\` + share,
		"--vfs-cache-mode", "full",
		"--vfs-cache-max-size", "10G",
		"--vfs-cache-max-age", "24h",
		"--cache-dir", cacheDir(),
		"--dir-cache-time", "30s",
		"--contimeout", "15s", "--timeout", "1m",
		"--log-file", logPath(), "--log-level", "NOTICE",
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
			return nil, lastLogError(t)
		default:
		}
		if driveExists(letter) {
			setExplorerLabel(share, label)
			return m, nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	m.kill()
	e := lastLogError(t)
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

func (m *mountProc) rc(method string, out any) error {
	req, err := http.NewRequest(http.MethodPost, "http://"+m.rcAddr+"/"+method, strings.NewReader("{}"))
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

// pendingUploads — сколько файлов из кэша ещё не догружено на сервер.
func (m *mountProc) pendingUploads() int {
	var st struct {
		DiskCache struct {
			InProgress int `json:"uploadsInProgress"`
			Queued     int `json:"uploadsQueued"`
		} `json:"diskCache"`
	}
	if err := m.rc("vfs/stats", &st); err != nil {
		return 0
	}
	return st.DiskCache.InProgress + st.DiskCache.Queued
}

// stop аккуратно отключает диск: ждёт загрузки файлов (до maxWait), потом выходит.
func (m *mountProc) stop(maxWait time.Duration, progress func(pending int)) {
	if !m.running() {
		return
	}
	m.stopping = true
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		n := m.pendingUploads()
		if n == 0 {
			break
		}
		if progress != nil {
			progress(n)
		}
		time.Sleep(time.Second)
	}
	_ = m.rc("core/quit", nil)
	select {
	case <-m.done:
	case <-time.After(15 * time.Second):
		m.kill()
	}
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
