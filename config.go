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
	ServerType  string `json:"serverType"` // "nextcloud" | "webdav" | "sftp"
	URL         string `json:"url"`
	User        string `json:"user"`
	Letter      string `json:"letter"`
	Label       string `json:"label"`
	Autostart   bool   `json:"autostart"`
	SavePass    bool   `json:"savePass"`
	Tray        bool   `json:"tray"`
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

func loadConfig() *Config {
	c := &Config{Label: "Облако", Autostart: true, SavePass: true, Tray: true, Reconnect: true}
	b, err := os.ReadFile(filepath.Join(appDir(), "config.json"))
	for i := 0; err != nil && i < len(legacyNames); i++ {
		b, err = os.ReadFile(filepath.Join(configRoot(), legacyNames[i], "config.json"))
	}
	if err == nil {
		_ = json.Unmarshal(b, c)
	}
	if c.ServerType == "" {
		c.ServerType = "sftp"
		if c.URL != "" { // NextcloudMount умел только Nextcloud
			c.ServerType = "nextcloud"
		}
	}
	return c
}

func (c *Config) save() {
	_ = os.MkdirAll(appDir(), 0o700)
	b, _ := json.MarshalIndent(c, "", "  ")
	_ = os.WriteFile(filepath.Join(appDir(), "config.json"), b, 0o600)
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

func credTarget(prefix, host, user string) string { return prefix + ":" + user + "@" + host }

func savePassword(host, user, pass string) {
	b := []byte(pass)
	c := credential{Type: 1, TargetName: w(credTarget(appName, host, user)), UserName: w(user), Persist: 2,
		BlobSize: uint32(len(b))}
	if len(b) > 0 {
		c.Blob = &b[0]
	}
	pCredWriteW.Call(uintptr(unsafe.Pointer(&c)), 0)
}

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

// loadPassword читает пароль; если его сохранила старая версия — переносит.
func loadPassword(host, user string) string {
	if p := readCred(credTarget(appName, host, user)); p != "" {
		return p
	}
	for _, old := range legacyNames {
		if p := readCred(credTarget(old, host, user)); p != "" {
			savePassword(host, user, p)
			pCredDeleteW.Call(uintptr(unsafe.Pointer(w(credTarget(old, host, user)))), 1, 0)
			return p
		}
	}
	return ""
}

func deletePassword(host, user string) {
	pCredDeleteW.Call(uintptr(unsafe.Pointer(w(credTarget(appName, host, user)))), 1, 0)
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
