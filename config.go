//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const appName = "DriveMount"

// ---------------- настройки ----------------

type Config struct {
	Disks     []*DiskConfig `json:"disks"`
	Autostart bool          `json:"autostart"`
	Tray      bool          `json:"tray"`
}

type DiskConfig struct {
	ID          string `json:"id"`         // имя записи с паролем и лога
	ServerType  string `json:"serverType"` // "nextcloud" | "webdav" | "sftp"
	URL         string `json:"url"`
	User        string `json:"user"`
	Letter      string `json:"letter"`
	Label       string `json:"label"`
	SavePass    bool   `json:"savePass"`
	AutoConnect bool   `json:"autoConnect"` // подключать при запуске программы
	Reconnect   bool   `json:"reconnect"`
}

// oldConfig — настройки версий, где диск был только один.
type oldConfig struct {
	ServerType  string `json:"serverType"`
	URL         string `json:"url"`
	User        string `json:"user"`
	Letter      string `json:"letter"`
	Label       string `json:"label"`
	SavePass    bool   `json:"savePass"`
	Reconnect   bool   `json:"reconnect"`
	WantMounted bool   `json:"wantMounted"`
}

func configRoot() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	return dir
}

func appDir() string { return filepath.Join(configRoot(), appName) }

// Папки предыдущих версий программы, от новой к старой.
var legacyNames = []string{"WebDAVMount", "NextcloudMount"}

func configPath() string { return filepath.Join(appDir(), "config.json") }

func loadConfig() *Config {
	c := &Config{Autostart: true, Tray: true}
	b, err := os.ReadFile(configPath())
	for i := 0; err != nil && i < len(legacyNames); i++ {
		b, err = os.ReadFile(filepath.Join(configRoot(), legacyNames[i], "config.json"))
	}
	if err != nil {
		return c
	}
	if json.Unmarshal(b, c) != nil {
		// Не потерять список дисков, если файл повреждён.
		_ = os.WriteFile(configPath()+".bad", b, 0o600)
		return &Config{Autostart: true, Tray: true}
	}
	if c.Disks == nil {
		c.migrate(b)
	}
	return c
}

// migrate переносит единственный диск и его пароль из старых настроек.
func (c *Config) migrate(b []byte) {
	o := oldConfig{Label: "Облако", SavePass: true, Reconnect: true}
	if json.Unmarshal(b, &o) != nil || o.URL == "" || o.User == "" || o.Letter == "" {
		return
	}
	if o.ServerType == "" { // NextcloudMount умел только Nextcloud
		o.ServerType = "nextcloud"
	}
	d := &DiskConfig{ID: randomHex(6), ServerType: o.ServerType, URL: o.URL, User: o.User, Letter: o.Letter,
		Label: o.Label, SavePass: o.SavePass, AutoConnect: o.WantMounted, Reconnect: o.Reconnect}
	host := ""
	if t, err := parseTarget(d.ServerType, d.URL, d.User); err == nil {
		host = t.Host
		if p := oldPassword(host, d.User); p != "" {
			savePassword(d, p)
		}
	}
	c.Disks = []*DiskConfig{d}
	_ = os.MkdirAll(appDir(), 0o700)
	_ = os.WriteFile(filepath.Join(appDir(), "config.v1.json"), b, 0o600) // на случай отката
	if c.save() == nil && host != "" && loadPassword(d) != "" {
		deleteOldPasswords(host, d.User)
	}
}

func (c *Config) save() error {
	if err := os.MkdirAll(appDir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, configPath())
}

// ---------------- адрес сервера ----------------

// target — куда подключаемся, в виде, понятном rclone.
type target struct {
	Type string // "nextcloud" | "webdav" | "sftp"
	Host string
	Port string
	URL  string // полный адрес WebDAV (для nextcloud и webdav)
	User string
}

func parseTarget(typ, raw, user string) (*target, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("не указан адрес сервера")
	}
	if typ == "sftp" {
		s := strings.TrimPrefix(raw, "sftp://")
		s = strings.TrimRight(s, "/")
		host, port := s, "22"
		if h, p, err := net.SplitHostPort(s); err == nil {
			host, port = h, p
		}
		if host == "" || strings.ContainsAny(host, "/ ") {
			return nil, errors.New("неверный адрес сервера — нужен вид host или host:порт")
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, errors.New("неверный порт")
		}
		return &target{Type: typ, Host: host, Port: port, User: user}, nil
	}

	s := strings.TrimRight(raw, "/")
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("неверный адрес сервера")
	}
	var segs []string
	for _, p := range strings.Split(strings.Trim(u.Path, "/"), "/") {
		if p != "" {
			segs = append(segs, p)
		}
	}
	if typ == "nextcloud" {
		segs = append(segs, "remote.php", "dav", "files", user)
	}
	esc := make([]string, len(segs))
	for i, p := range segs {
		esc[i] = url.PathEscape(p)
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return &target{
		Type: typ,
		Host: u.Hostname(),
		Port: port,
		URL:  u.Scheme + "://" + u.Host + "/" + strings.Join(esc, "/"),
		User: user,
	}, nil
}

// ---------------- старые подключения Windows (WebDAV через WebClient) ----------------

func driveRemote(letter string) (string, bool) {
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	r, _, _ := pWNetGetConnectionW.Call(uintptr(unsafe.Pointer(w(letter+":"))),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)))
	if r != 0 {
		return "", false
	}
	return syscall.UTF16ToString(buf), true
}

func driveType(letter string) uintptr {
	r, _, _ := pGetDriveTypeW.Call(uintptr(unsafe.Pointer(w(letter + `:\`))))
	return r
}

// driveExists: на букве что-то есть (DRIVE_NO_ROOT_DIR = 1 означает «пусто»).
func driveExists(letter string) bool { return driveType(letter) != 1 }

// removeWindowsMapping убирает обычное сетевое подключение Windows на букве
// (например, оставшееся от WebDAV Mount).
func removeWindowsMapping(letter string) {
	pWNetCancelConnection2W.Call(uintptr(unsafe.Pointer(w(letter+":"))), 1, 1)
}

func freeLetters() []string {
	mask, _, _ := pGetLogicalDrives.Call()
	var out []string
	for i := 3; i < 26; i++ { // D..Z
		if mask&(1<<uint(i)) == 0 {
			out = append(out, string(rune('A'+i)))
		}
	}
	return out
}

// ---------------- реестр ----------------

func regSet(root uintptr, path, name string, typ uint32, data unsafe.Pointer, size uint32) error {
	var h uintptr
	r, _, _ := pRegCreateKeyExW.Call(root, uintptr(unsafe.Pointer(w(path))), 0, 0, 0, KEY_WRITE, 0,
		uintptr(unsafe.Pointer(&h)), 0)
	if r != 0 {
		return syscall.Errno(r)
	}
	defer pRegCloseKey.Call(h)
	r, _, _ = pRegSetValueExW.Call(h, uintptr(unsafe.Pointer(w(name))), 0, uintptr(typ), uintptr(data), uintptr(size))
	if r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

func regSetString(root uintptr, path, name, value string) error {
	u := syscall.StringToUTF16(value)
	return regSet(root, path, name, REG_SZ, unsafe.Pointer(&u[0]), uint32(len(u)*2))
}

func regDelete(root uintptr, path, name string) {
	var h uintptr
	r, _, _ := pRegCreateKeyExW.Call(root, uintptr(unsafe.Pointer(w(path))), 0, 0, 0, KEY_WRITE, 0,
		uintptr(unsafe.Pointer(&h)), 0)
	if r != 0 {
		return
	}
	pRegDeleteValueW.Call(h, uintptr(unsafe.Pointer(w(name))))
	pRegCloseKey.Call(h)
}

func regGetString(root uintptr, path, name string) string {
	buf := make([]uint16, 1024)
	size := uint32(len(buf) * 2)
	r, _, _ := pRegGetValueW.Call(root, uintptr(unsafe.Pointer(w(path))), uintptr(unsafe.Pointer(w(name))),
		0x00000002|0x00020000, // RRF_RT_REG_SZ | RRF_SUBKEY_WOW6432KEY
		0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r != 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

// systemDark: в Windows выбрана тёмная тема для приложений.
func systemDark() bool {
	v, size := uint32(1), uint32(4)
	r, _, _ := pRegGetValueW.Call(HKEY_CURRENT_USER,
		uintptr(unsafe.Pointer(w(`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`))),
		uintptr(unsafe.Pointer(w("AppsUseLightTheme"))), 0x10, // RRF_RT_REG_DWORD
		0, uintptr(unsafe.Pointer(&v)), uintptr(unsafe.Pointer(&size)))
	return r == 0 && v == 0
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func setAutostart(on bool) {
	for _, old := range legacyNames {
		regDelete(HKEY_CURRENT_USER, runKey, old) // записи старых версий
	}
	if !on {
		regDelete(HKEY_CURRENT_USER, runKey, appName)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	_ = regSetString(HKEY_CURRENT_USER, runKey, appName, `"`+exe+`" --autostart`)
}

// ---------------- пароли (Диспетчер учётных данных) ----------------

func credName(d *DiskConfig) string { return appName + ":" + d.ID }

func savePassword(d *DiskConfig, pass string) {
	b := []byte(pass)
	c := credential{Type: 1, TargetName: w(credName(d)), UserName: w(d.User), Persist: 2,
		BlobSize: uint32(len(b))}
	if len(b) > 0 {
		c.Blob = &b[0]
	}
	pCredWriteW.Call(uintptr(unsafe.Pointer(&c)), 0)
}

func loadPassword(d *DiskConfig) string { return readCred(credName(d)) }

func deletePassword(d *DiskConfig) { deleteCred(credName(d)) }

func deleteCred(t string) { pCredDeleteW.Call(uintptr(unsafe.Pointer(w(t))), 1, 0) }

func readCred(t string) string {
	var pc *credential
	r, _, _ := pCredReadW.Call(uintptr(unsafe.Pointer(w(t))), 1, 0, uintptr(unsafe.Pointer(&pc)))
	if r == 0 || pc == nil {
		return ""
	}
	defer pCredFree.Call(uintptr(unsafe.Pointer(pc)))
	if pc.Blob == nil || pc.BlobSize == 0 {
		return ""
	}
	return string(unsafe.Slice(pc.Blob, pc.BlobSize))
}

// Раньше пароль хранился под именем «программа:логин@сервер».
func oldPasswordNames(host, user string) []string {
	var out []string
	for _, n := range append([]string{appName}, legacyNames...) {
		out = append(out, n+":"+user+"@"+host)
	}
	return out
}

func oldPassword(host, user string) string {
	for _, t := range oldPasswordNames(host, user) {
		if p := readCred(t); p != "" {
			return p
		}
	}
	return ""
}

func deleteOldPasswords(host, user string) {
	for _, t := range oldPasswordNames(host, user) {
		deleteCred(t)
	}
}

// ---------------- запуск с правами администратора ----------------

func runElevated(file, params string) (uint32, error) {
	sei := shellExecuteInfo{FMask: 0x40, LpVerb: w("runas"), LpFile: w(file), LpParameters: w(params), NShow: 0}
	sei.CbSize = uint32(unsafe.Sizeof(sei))
	r, _, e := pShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r == 0 {
		if e == syscall.Errno(1223) {
			return 0, errors.New("нужно разрешить запрос администратора")
		}
		return 0, fmt.Errorf("не удалось запустить %s: %v", filepath.Base(file), e)
	}
	defer pCloseHandle.Call(sei.HProcess)
	pWaitForSingleObject.Call(sei.HProcess, 0xFFFFFFFF)
	var code uint32
	pGetExitCodeProcess.Call(sei.HProcess, uintptr(unsafe.Pointer(&code)))
	return code, nil
}
