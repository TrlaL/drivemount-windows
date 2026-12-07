//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	mpr      = syscall.NewLazyDLL("mpr.dll")

	pRegisterClassExW              = user32.NewProc("RegisterClassExW")
	pCreateWindowExW               = user32.NewProc("CreateWindowExW")
	pDefWindowProcW                = user32.NewProc("DefWindowProcW")
	pGetMessageW                   = user32.NewProc("GetMessageW")
	pTranslateMessage              = user32.NewProc("TranslateMessage")
	pDispatchMessageW              = user32.NewProc("DispatchMessageW")
	pIsDialogMessageW              = user32.NewProc("IsDialogMessageW")
	pPostQuitMessage               = user32.NewProc("PostQuitMessage")
	pPostMessageW                  = user32.NewProc("PostMessageW")
	pSendMessageW                  = user32.NewProc("SendMessageW")
	pShowWindow                    = user32.NewProc("ShowWindow")
	pSetForegroundWindow           = user32.NewProc("SetForegroundWindow")
	pDestroyWindow                 = user32.NewProc("DestroyWindow")
	pLoadCursorW                   = user32.NewProc("LoadCursorW")
	pGetWindowTextW                = user32.NewProc("GetWindowTextW")
	pGetWindowTextLengthW          = user32.NewProc("GetWindowTextLengthW")
	pSetWindowTextW                = user32.NewProc("SetWindowTextW")
	pEnableWindow                  = user32.NewProc("EnableWindow")
	pAdjustWindowRectEx            = user32.NewProc("AdjustWindowRectEx")
	pGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	pSetTimer                      = user32.NewProc("SetTimer")
	pCreatePopupMenu               = user32.NewProc("CreatePopupMenu")
	pAppendMenuW                   = user32.NewProc("AppendMenuW")
	pTrackPopupMenu                = user32.NewProc("TrackPopupMenu")
	pDestroyMenu                   = user32.NewProc("DestroyMenu")
	pGetCursorPos                  = user32.NewProc("GetCursorPos")
	pRegisterWindowMessageW        = user32.NewProc("RegisterWindowMessageW")
	pFindWindowW                   = user32.NewProc("FindWindowW")
	pGetDC                         = user32.NewProc("GetDC")
	pReleaseDC                     = user32.NewProc("ReleaseDC")
	pSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	pSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	pGetSysColorBrush              = user32.NewProc("GetSysColorBrush")
	pGetSysColor                   = user32.NewProc("GetSysColor")
	pCreateIconIndirect            = user32.NewProc("CreateIconIndirect")
	pInvalidateRect                = user32.NewProc("InvalidateRect")
	pMessageBoxW                   = user32.NewProc("MessageBoxW")
	pSetWindowPos                  = user32.NewProc("SetWindowPos")
	pGetDpiForWindow               = user32.NewProc("GetDpiForWindow")

	pCreateFontW      = gdi32.NewProc("CreateFontW")
	pGetDeviceCaps    = gdi32.NewProc("GetDeviceCaps")
	pSetTextColor     = gdi32.NewProc("SetTextColor")
	pSetBkColor       = gdi32.NewProc("SetBkColor")
	pCreateDIBSection = gdi32.NewProc("CreateDIBSection")
	pCreateBitmap     = gdi32.NewProc("CreateBitmap")
	pDeleteObject     = gdi32.NewProc("DeleteObject")

	pGetModuleHandleW    = kernel32.NewProc("GetModuleHandleW")
	pCreateMutexW        = kernel32.NewProc("CreateMutexW")
	pCreateActCtxW       = kernel32.NewProc("CreateActCtxW")
	pActivateActCtx      = kernel32.NewProc("ActivateActCtx")
	pWaitForSingleObject = kernel32.NewProc("WaitForSingleObject")
	pGetExitCodeProcess  = kernel32.NewProc("GetExitCodeProcess")
	pCloseHandle         = kernel32.NewProc("CloseHandle")
	pGetLogicalDrives    = kernel32.NewProc("GetLogicalDrives")
	pGetDriveTypeW       = kernel32.NewProc("GetDriveTypeW")
	pCreateJobObjectW    = kernel32.NewProc("CreateJobObjectW")
	pSetInformationJob   = kernel32.NewProc("SetInformationJobObject")
	pAssignProcessToJob  = kernel32.NewProc("AssignProcessToJobObject")
	pOpenProcess         = kernel32.NewProc("OpenProcess")

	pShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	pShellExecuteW    = shell32.NewProc("ShellExecuteW")
	pShellExecuteExW  = shell32.NewProc("ShellExecuteExW")
	pSHChangeNotify   = shell32.NewProc("SHChangeNotify")

	pRegCreateKeyExW = advapi32.NewProc("RegCreateKeyExW")
	pRegSetValueExW  = advapi32.NewProc("RegSetValueExW")
	pRegDeleteValueW = advapi32.NewProc("RegDeleteValueW")
	pRegCloseKey     = advapi32.NewProc("RegCloseKey")
	pRegGetValueW    = advapi32.NewProc("RegGetValueW")
	pCredWriteW      = advapi32.NewProc("CredWriteW")
	pCredReadW       = advapi32.NewProc("CredReadW")
	pCredDeleteW     = advapi32.NewProc("CredDeleteW")
	pCredFree        = advapi32.NewProc("CredFree")

	pWNetAddConnection2W    = mpr.NewProc("WNetAddConnection2W")
	pWNetCancelConnection2W = mpr.NewProc("WNetCancelConnection2W")
	pWNetGetConnectionW     = mpr.NewProc("WNetGetConnectionW")
)

const (
	WM_NULL           = 0x0000
	WM_DESTROY        = 0x0002
	WM_CLOSE          = 0x0010
	WM_SETFONT        = 0x0030
	WM_SETICON        = 0x0080
	WM_COMMAND        = 0x0111
	WM_TIMER          = 0x0113
	WM_CTLCOLORSTATIC = 0x0138
	WM_LBUTTONUP      = 0x0202
	WM_LBUTTONDBLCLK  = 0x0203
	WM_RBUTTONUP      = 0x0205
	WM_DPICHANGED     = 0x02E0
	WM_APP            = 0x8000
	EN_CHANGE         = 0x0300
	CBN_SELCHANGE     = 0x0001
	SWP_NOZORDER      = 0x0004
	SWP_NOACTIVATE    = 0x0010

	WS_OVERLAPPED       = 0x00000000
	WS_CAPTION          = 0x00C00000
	WS_SYSMENU          = 0x00080000
	WS_MINIMIZEBOX      = 0x00020000
	WS_CHILD            = 0x40000000
	WS_VISIBLE          = 0x10000000
	WS_TABSTOP          = 0x00010000
	WS_VSCROLL          = 0x00200000
	WS_EX_CLIENTEDGE    = 0x00000200
	WS_EX_CONTROLPARENT = 0x00010000

	ES_PASSWORD      = 0x0020
	ES_AUTOHSCROLL   = 0x0080
	CBS_DROPDOWNLIST = 0x0003
	BS_DEFPUSHBUTTON = 0x0001
	BS_AUTOCHECKBOX  = 0x0003

	BM_GETCHECK        = 0x00F0
	BM_SETCHECK        = 0x00F1
	CB_ADDSTRING       = 0x0143
	CB_GETCURSEL       = 0x0147
	CB_GETLBTEXT       = 0x0148
	CB_SETCURSEL       = 0x014E
	CB_FINDSTRINGEXACT = 0x0158

	SW_HIDE       = 0
	SW_SHOWNORMAL = 1
	SW_SHOW       = 5
	SW_RESTORE    = 9

	COLOR_WINDOW = 5

	MF_STRING       = 0x0000
	MF_GRAYED       = 0x0001
	MF_SEPARATOR    = 0x0800
	TPM_RIGHTBUTTON = 0x0002
	TPM_RETURNCMD   = 0x0100

	NIM_ADD     = 0
	NIM_MODIFY  = 1
	NIM_DELETE  = 2
	NIF_MESSAGE = 0x01
	NIF_ICON    = 0x02
	NIF_TIP     = 0x04
	NIF_INFO    = 0x10
	NIIF_INFO   = 0x01
	NIIF_ERROR  = 0x03

	HKEY_CURRENT_USER  = 0x80000001
	HKEY_LOCAL_MACHINE = 0x80000002
	KEY_WRITE          = 0x20006
	REG_SZ             = 1
	REG_DWORD          = 4
)

type point struct{ X, Y int32 }

type msgT struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
	Private uint32
}

type rect struct{ Left, Top, Right, Bottom int32 }

type wndClassEx struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

type netResource struct {
	DwScope       uint32
	DwType        uint32
	DwDisplayType uint32
	DwUsage       uint32
	LpLocalName   *uint16
	LpRemoteName  *uint16
	LpComment     *uint16
	LpProvider    *uint16
}

type credential struct {
	Flags          uint32
	Type           uint32
	TargetName     *uint16
	Comment        *uint16
	LastWritten    [2]uint32
	BlobSize       uint32
	Blob           *byte
	Persist        uint32
	AttributeCount uint32
	Attributes     uintptr
	TargetAlias    *uint16
	UserName       *uint16
}

type shellExecuteInfo struct {
	CbSize       uint32
	FMask        uint32
	Hwnd         uintptr
	LpVerb       *uint16
	LpFile       *uint16
	LpParameters *uint16
	LpDirectory  *uint16
	NShow        int32
	HInstApp     uintptr
	LpIDList     uintptr
	LpClass      *uint16
	HkeyClass    uintptr
	DwHotKey     uint32
	HIcon        uintptr
	HProcess     uintptr
}

type actCtx struct {
	CbSize                 uint32
	DwFlags                uint32
	LpSource               *uint16
	WProcessorArchitecture uint16
	WLangID                uint16
	LpAssemblyDirectory    *uint16
	LpResourceName         *uint16
	LpApplicationName      *uint16
	HModule                uintptr
}

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type jobBasicLimit struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobExtendedLimit struct {
	Basic                 jobBasicLimit
	IoCounters            [6]uint64
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type iconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
}

// w converts a Go string to a NUL-terminated UTF-16 pointer.
// Always convert to uintptr inline inside the .Call(...) argument list.
func w(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		p, _ = syscall.UTF16PtrFromString("")
	}
	return p
}

func rgb(r, g, b uint32) uintptr { return uintptr(r | g<<8 | b<<16) }

func sendMsg(h uintptr, m uint32, wp, lp uintptr) uintptr {
	r, _, _ := pSendMessageW.Call(h, uintptr(m), wp, lp)
	return r
}

func postMsg(h uintptr, m uint32, wp, lp uintptr) {
	pPostMessageW.Call(h, uintptr(m), wp, lp)
}

func getText(h uintptr) string {
	n, _, _ := pGetWindowTextLengthW.Call(h)
	buf := make([]uint16, n+1)
	pGetWindowTextW.Call(h, uintptr(unsafe.Pointer(&buf[0])), n+1)
	return syscall.UTF16ToString(buf)
}

func setText(h uintptr, s string) {
	pSetWindowTextW.Call(h, uintptr(unsafe.Pointer(w(s))))
}

func enable(h uintptr, on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	pEnableWindow.Call(h, v)
}

func copyUTF16(dst []uint16, s string) {
	u := syscall.StringToUTF16(s)
	if len(u) > len(dst) {
		u = u[:len(dst)]
		u[len(u)-1] = 0
	}
	copy(dst, u)
}

func messageBox(text, title string) {
	pMessageBoxW.Call(0, uintptr(unsafe.Pointer(w(text))), uintptr(unsafe.Pointer(w(title))), 0x40)
}

const (
	MB_YESNOCANCEL = 0x3
	MB_YESNO       = 0x4
	IDYES          = 6
	IDNO           = 7
)

// askBox задаёт вопрос; по умолчанию выбрана вторая кнопка («Нет»).
func askBox(owner uintptr, text, title string, buttons uintptr) int {
	const flags = 0x30 | 0x100 | 0x10000 // MB_ICONWARNING | MB_DEFBUTTON2 | MB_SETFOREGROUND
	r, _, _ := pMessageBoxW.Call(owner, uintptr(unsafe.Pointer(w(text))), uintptr(unsafe.Pointer(w(title))), buttons|flags)
	return int(r)
}
