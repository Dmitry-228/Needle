//go:build windows

package main

import (
	_ "embed"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

func systemDLL(name string) *syscall.LazyDLL {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = "C:\\Windows"
	}
	return syscall.NewLazyDLL(filepath.Join(root, "System32", name))
}

var (
	user32   = systemDLL("user32.dll")
	kernel32 = systemDLL("kernel32.dll")
	gdi32    = systemDLL("gdi32.dll")
	shell32  = systemDLL("shell32.dll")
	dwmapi   = systemDLL("dwmapi.dll")
	advapi32 = systemDLL("advapi32.dll")
)

// Resolve procedures once, rather than allocate a LazyProc on every paint.
//
//go:embed icon.png
var iconPNG []byte
var nativeIcon uintptr

var apiMu sync.Mutex
var api = map[string]*syscall.LazyProc{}

//go:uintptrescapes
func call(d *syscall.LazyDLL, n string, a ...uintptr) uintptr {
	key := d.Name + "!" + n
	apiMu.Lock()
	p := api[key]
	if p == nil {
		p = d.NewProc(n)
		api[key] = p
	}
	apiMu.Unlock()
	r, _, _ := p.Call(a...)
	return r
}
func u16(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }
func up(n int32) uintptr   { return uintptr(int64(n)) }
func color(r, g, b byte) uintptr {
	return uintptr(r) | uintptr(g)<<8 | uintptr(b)<<16
}

type rect struct{ left, top, right, bottom int32 }
type point struct{ x, y int32 }
type message struct {
	hwnd           uintptr
	msg            uint32
	wparam, lparam uintptr
	time           uint32
	pt             point
	private        uint32
}
type winclass struct {
	size, style                        uint32
	wndProc                            uintptr
	clsExtra, wndExtra                 int32
	instance, icon, cursor, background uintptr
	menuName, className                *uint16
	iconSmall                          uintptr
}
type paintStruct struct {
	hdc                uintptr
	erase              int32
	rect               rect
	restore, incUpdate int32
	reserved           [32]byte
}
type monitorInfo struct {
	size          uint32
	monitor, work rect
	flags         uint32
}
type notifyIcon struct {
	size                uint32
	hwnd                uintptr
	id, flags, callback uint32
	icon                uintptr
	tip                 [128]uint16
	state, stateMask    uint32
	info                [256]uint16
	timeout             uint32
	infoTitle           [64]uint16
	infoFlags           uint32
	guid                [16]byte
	balloonIcon         uintptr
}

const (
	wmDestroy       = 0x0002
	wmActivate      = 0x0006
	wmSetFocus      = 0x0007
	wmPaint         = 0x000F
	wmClose         = 0x0010
	wmEndSession    = 0x0016
	wmDeviceChange  = 0x0219
	wmSettingChange = 0x001A
	wmThemeChanged  = 0x031A
	wmComposition   = 0x031E
	wmDPIChanged    = 0x02E0
	wmIMEStart      = 0x010D
	wmIMEEnd        = 0x010E
	wmErase         = 0x0014
	wmCommand       = 0x0111
	wmTimer         = 0x0113
	wmCtlColorEdit  = 0x0133
	wmHotkey        = 0x0312
	wmKeydown       = 0x0100
	wmChar          = 0x0102
	wmLButtonDown   = 0x0201
	wmRButtonUp     = 0x0205
	wmApp           = 0x8000
	wmTray          = wmApp + 1
	wmResults       = wmApp + 2
	wmIndex         = wmApp + 3
	wmReveal        = wmApp + 4
	wmPublished     = wmApp + 5
	wmIcons         = wmApp + 6
	wsPopup         = 0x80000000
	wsChild         = 0x40000000
	wsVisible       = 0x10000000
	wsClipChildren  = 0x02000000
	wsExToolWindow  = 0x80
	wsExTopmost     = 0x8
	emSetMargins    = 0x00D3
	emSetCueBanner  = 0x1501
	emSetSel        = 0x00B1
	vkEscape        = 0x1B
	vkReturn        = 0x0D
	vkUp            = 0x26
	vkDown          = 0x28
	nimAdd          = 0
	nimDelete       = 2
	idSearch        = 1
	idRefresh       = 2
	idExit          = 3
	idStartup       = 4
	idPersonalize   = 5
	idTimerSearch   = 1
)

var (
	hwnd, edit, instance, editProc                   uintptr
	bgBrush, mainFont, smallFont, editFont, boldFont uintptr
	titleClass                                             = u16("NeedleNativeSearchWindowV1")
	scale                                            int32 = 96
	width                                            int32 = 680
	windowHeight                                     int32 = 128
	visible                                          bool
	selection                                        int
	results                                          []result
	query                                            string
	searchErr                                        string
	hotkeyName                                       = "Alt + Space"
	indexDir, appsIndex, filesIndex                  string
	indexer                                          *indexService
	generation                                       atomic.Uint64
	scanCount                                        atomic.Int64
	scanning                                         atomic.Bool
	indexed                                          atomic.Bool
	shutdown                                         atomic.Bool
	indexStatus                                      atomic.Value
	pendingMu                                        sync.Mutex
	pending                                          searchResponse
	queue                                            = make(chan searchRequest, 1)
	trayData                                         notifyIcon
	trayAdded                                        bool
	suppressEdit                                     bool
	nativeCue                                        bool
	editComposing                                    bool
	taskbarCreated                                   uintptr
)

var maxVisibleRows = 9
var launcherWork rect

const (
	resultsStart = 86
	resultHeight = 54
	footerHeight = 40
)

type searchRequest struct {
	gen uint64
	q   string
}
type searchResponse struct {
	gen uint64
	r   []result
	err error
}

func dpi(v int32) int32 { return (v*scale + 48) / 96 }
func lparamPoint(p uintptr) point {
	return point{int32(int16(p & 0xffff)), int32(int16((p >> 16) & 0xffff))}
}
func post(msg uint32) {
	if hwnd != 0 {
		call(user32, "PostMessageW", hwnd, uintptr(msg), 0, 0)
	}
}
func invalid() { call(user32, "InvalidateRect", hwnd, 0, 0) }
func notify(s string) {
	call(user32, "MessageBoxW", hwnd, uintptr(unsafe.Pointer(u16(s))), uintptr(unsafe.Pointer(u16("Needle"))), 0x40)
}
func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func main() {
	runtime.LockOSThread()
	debug.SetGCPercent(75)
	debug.SetMemoryLimit(48 << 20) // Go-managed memory target, not a process RAM guarantee.
	mutex, _, err := kernel32.NewProc("CreateMutexW").Call(0, 0, uintptr(unsafe.Pointer(u16("Local\\Needle.Native.Search.1"))))
	if mutex == 0 {
		return
	}
	defer call(kernel32, "CloseHandle", mutex)
	if err == syscall.Errno(183) {
		other := call(user32, "FindWindowW", uintptr(unsafe.Pointer(titleClass)), 0)
		if other != 0 {
			call(user32, "PostMessageW", other, wmReveal, 0, 0)
		}
		return
	}
	defer func() { shutdown.Store(true) }()
	// Per-monitor DPI awareness supported on Windows 10+.
	if p := user32.NewProc("SetProcessDpiAwarenessContext"); p.Find() == nil {
		p.Call(^uintptr(3))
	}
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		local = os.TempDir()
	}
	indexDir = filepath.Join(local, "Needle")
	if e := os.MkdirAll(indexDir, 0700); e != nil {
		notify("Не удалось создать каталог индекса: " + e.Error())
		return
	}
	appsIndex = filepath.Join(indexDir, "apps.ndx")
	filesIndex = filepath.Join(indexDir, "files.ndx")
	look, _ = loadAppearance(appearancePath())
	indexed.Store(exists(filesIndex))
	indexStatus.Store("")
	instance = call(kernel32, "GetModuleHandleW", 0)
	wc := winclass{size: uint32(unsafe.Sizeof(winclass{})), wndProc: syscall.NewCallback(wndProc), instance: instance, cursor: call(user32, "LoadCursorW", 0, 32512), className: titleClass}
	nativeIcon = call(user32, "CreateIconFromResourceEx", uintptr(unsafe.Pointer(&iconPNG[0])), uintptr(len(iconPNG)), 1, 0x00030000, 32, 32, 0)
	if nativeIcon == 0 {
		nativeIcon = call(user32, "LoadIconW", 0, 32516)
	}
	wc.icon = nativeIcon
	wc.iconSmall = wc.icon
	if call(user32, "RegisterClassExW", uintptr(unsafe.Pointer(&wc))) == 0 {
		notify("Не удалось зарегистрировать главное окно.")
		return
	}
	hwnd = call(user32, "CreateWindowExW", wsExToolWindow|wsExTopmost, uintptr(unsafe.Pointer(titleClass)), uintptr(unsafe.Pointer(u16("Needle"))), wsPopup|wsClipChildren, 0, 0, up(width), up(windowHeight), 0, 0, instance, 0)
	if hwnd == 0 {
		notify("Не удалось создать главное окно.")
		return
	}
	// EDIT is native: keyboard layouts, IME, clipboard and accessibility.
	edit = call(user32, "CreateWindowExW", 0, uintptr(unsafe.Pointer(u16("EDIT"))), uintptr(unsafe.Pointer(u16(""))), wsChild|wsVisible|0x80, 60, 20, 540, 32, hwnd, 100, instance, 0)
	if edit == 0 {
		notify("Не удалось создать строку поиска.")
		return
	}
	editProc = call(user32, "SetWindowLongPtrW", edit, up(-4), syscall.NewCallback(editWndProc))
	call(user32, "SendMessageW", edit, 0xC5, 512, 0) // limit input size
	call(user32, "SendMessageW", edit, emSetMargins, 3, 0)
	nativeCue = call(user32, "SendMessageW", edit, emSetCueBanner, 1, uintptr(unsafe.Pointer(u16("Поиск по компьютеру…")))) != 0
	applyAppearance()
	taskbarCreated = call(user32, "RegisterWindowMessageW", uintptr(unsafe.Pointer(u16("TaskbarCreated"))))
	addTray()
	if call(user32, "RegisterHotKey", hwnd, 1, 0x4001, 0x20) == 0 {
		hotkeyName = "Ctrl + Alt + Space"
		if call(user32, "RegisterHotKey", hwnd, 1, 0x4003, 0x20) == 0 {
			hotkeyName = "Из трея"
			notify("Alt + Space и Ctrl + Alt + Space заняты. Needle можно открыть из области уведомлений.")
		} else {
			notify("Alt + Space занят. Используется Ctrl + Alt + Space.")
		}
	}
	indexer = startIndexer(filepath.Join(indexDir, "index-v2.sqlite3"), appsIndex, filesIndex)
	defer indexer.close()
	go searchWorker()
	go iconWorker()
	background := false
	for _, a := range os.Args[1:] {
		if a == "--background" {
			background = true
		}
	}
	if !background {
		showWindow()
	}
	var msg message
	for {
		r := int32(call(user32, "GetMessageW", uintptr(unsafe.Pointer(&msg)), 0, 0, 0))
		if r <= 0 {
			break
		}
		// Consume edit shortcuts before TranslateMessage can generate a second
		// edit or insert a control character into the classic EDIT control.
		if msg.hwnd == edit && msg.msg == wmKeydown && !editComposing &&
			handleSearchShortcut(edit, msg.wparam) {
			continue
		}
		if person.window != 0 && call(user32, "IsDialogMessageW", person.window, uintptr(unsafe.Pointer(&msg))) != 0 {
			continue
		}
		call(user32, "TranslateMessage", uintptr(unsafe.Pointer(&msg)))
		call(user32, "DispatchMessageW", uintptr(unsafe.Pointer(&msg)))
	}
}

func fixedRoots() []indexRoot {
	var roots []indexRoot
	masks := call(kernel32, "GetLogicalDrives")
	for i := 0; i < 26; i++ {
		if masks&(1<<i) == 0 {
			continue
		}
		p := fmt.Sprintf("%c:\\", 'A'+i)
		if call(kernel32, "GetDriveTypeW", uintptr(unsafe.Pointer(u16(p)))) == 3 {
			roots = append(roots, indexRoot{p, false})
		}
	}
	if len(roots) == 0 {
		if h, e := os.UserHomeDir(); e == nil {
			roots = append(roots, indexRoot{h, false})
		}
	}
	return roots
}
func appRoots() []indexRoot {
	var roots []indexRoot
	for _, e := range []string{"APPDATA", "ProgramData"} {
		if b := os.Getenv(e); b != "" {
			p := filepath.Join(b, "Microsoft", "Windows", "Start Menu", "Programs")
			if exists(p) {
				roots = append(roots, indexRoot{p, true})
			}
		}
	}
	return roots
}
func skipEntry(path string, d fs.DirEntry) bool {
	if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return true
	}
	if strings.EqualFold(path, indexDir) {
		return true
	}
	if !d.IsDir() {
		return false
	}
	// Skip caches, system directories, and junctions; don't traverse system infrastructure.
	if excludedDirectory(d.Name()) {
		return true
	}
	// Start menu is separately indexed; Program Files are scanned so portable and installed executables are found.
	// Check directory reparse points to avoid junction cycles.
	if info, e := d.Info(); e == nil {
		if a, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && a.FileAttributes&0x400 != 0 {
			return true
		}
	}
	return false
}
func excludedDirectory(name string) bool {
	switch strings.ToLower(name) {
	case "$recycle.bin", "system volume information", "windows", "$windows.~bt", "$windows.~ws", "programdata", "appdata", "windowsapps", "$winreagent", "recovery", "config.msi", ".git", "node_modules", ".cache", ".venv", "__pycache__":
		return true
	}
	return false
}
func skipApp(path string, d fs.DirEntry) bool { return d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 }
func groupNumber(n int64) string {
	s := fmt.Sprint(n)
	var out strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out.WriteByte(' ')
		}
		out.WriteRune(c)
	}
	return out.String()
}
func searchWorker() {
	for req := range queue {
		if shutdown.Load() {
			return
		}
		cancel := func() bool { return generation.Load() != req.gen || shutdown.Load() }
		r, e := makeResultsWith(indexer.search, req.q, cancel)
		if cancel() {
			continue
		}
		pendingMu.Lock()
		pending = searchResponse{req.gen, r, e}
		pendingMu.Unlock()
		post(wmResults)
	}
}
func scheduleSearch() {
	g := generation.Add(1)
	_ = g
	searchErr = ""
	call(user32, "KillTimer", hwnd, idTimerSearch)
	if strings.TrimSpace(query) == "" {
		results = nil
		selection = 0
		resize(false)
		invalid()
		return
	}
	call(user32, "SetTimer", hwnd, idTimerSearch, 100, 0)
}
func dispatchSearch() {
	req := searchRequest{generation.Load(), query}
	select {
	case queue <- req:
	default:
		select {
		case <-queue:
		default:
		}
		select {
		case queue <- req:
		default:
		}
	}
}
func editText() string {
	n := call(user32, "GetWindowTextLengthW", edit)
	if n > 512 {
		n = 512
	}
	b := make([]uint16, n+1)
	call(user32, "GetWindowTextW", edit, uintptr(unsafe.Pointer(&b[0])), n+1)
	return syscall.UTF16ToString(b)
}
func showWindow() {
	if visible {
		hideWindow()
		return
	}
	// Locate monitor under cursor; keep the window on that monitor.
	var pt point
	call(user32, "GetCursorPos", uintptr(unsafe.Pointer(&pt)))
	mon := call(user32, "MonitorFromPoint", uintptr(uint32(pt.x))|uintptr(uint64(uint32(pt.y))<<32), 2)
	launcherWork = monitorWork(mon)
	// Move first so per-monitor DPI calculation is correct.
	call(user32, "SetWindowPos", hwnd, 0, up(launcherWork.left+20), up(launcherWork.top+20), 0, 0, 0x15)
	if p := user32.NewProc("GetDpiForWindow"); p.Find() == nil {
		d, _, _ := p.Call(hwnd)
		if d >= 96 && d <= 384 {
			scale = int32(d)
		}
	}
	setupFonts()
	visible = true
	results = nil
	selection = 0
	query = ""
	searchErr = ""
	suppressEdit = true
	call(user32, "SetWindowTextW", edit, uintptr(unsafe.Pointer(u16(""))))
	suppressEdit = false
	resize(true)
	refreshBackdrop()
	call(user32, "ShowWindow", hwnd, 5)
	call(user32, "SetForegroundWindow", hwnd)
	call(user32, "SetFocus", edit)
	invalid()
}
func hideWindow() {
	if !visible {
		return
	}
	visible = false
	closePersonalization()
	generation.Add(1)
	clearResultIcons()
	call(user32, "KillTimer", hwnd, idTimerSearch)
	call(user32, "ShowWindow", hwnd, 0)
	if glass {
		refreshBackdrop()
	}
	results = nil
	query = ""
	selection = 0
}
func setupFonts() {
	old := []uintptr{mainFont, smallFont, editFont, boldFont}
	mainFont = uiFont(16, 400)
	smallFont = uiFont(13, 400)
	editFont = uiFont(26, 400)
	boldFont = uiFont(16, 600)
	call(user32, "SendMessageW", edit, 0x30, editFont, 1)
	for _, f := range old {
		if f != 0 {
			call(gdi32, "DeleteObject", f)
		}
	}
}
func uiFont(size int32, weight uintptr) uintptr {
	return call(gdi32, "CreateFontW", up(-dpi(size)), 0, 0, 0, weight, 0, 0, 0, 1, 0, 0, 4, 0, uintptr(unsafe.Pointer(u16("Segoe UI"))))
}

func monitorWork(mon uintptr) rect {
	mi := monitorInfo{size: uint32(unsafe.Sizeof(monitorInfo{}))}
	if call(user32, "GetMonitorInfoW", mon, uintptr(unsafe.Pointer(&mi))) == 0 {
		call(user32, "SystemParametersInfoW", 0x30, 0, uintptr(unsafe.Pointer(&mi.work)), 0)
	}
	return mi.work
}

func positionEdit() {
	call(user32, "MoveWindow", edit, up(dpi(65)), up(dpi(27)), up(max(1, width-dpi(144))), up(dpi(37)), 1)
}
func resize(recenter bool) {
	if !visible {
		return
	}
	work := launcherWork
	y := work.top + (work.bottom-work.top)/5
	maxVisibleRows = min(9, max(1, int((work.bottom-y-dpi(resultsStart+footerHeight+12))/dpi(resultHeight))))
	w := min(dpi(look.Width), max(dpi(200), work.right-work.left-dpi(32)))
	h := dpi(resultsStart + footerHeight + int32(min(maxVisibleRows, len(results)))*resultHeight)
	if recenter || w != width || h != windowHeight {
		width, windowHeight = w, h
		x := launcherLeft(work, w)
		call(user32, "SetWindowPos", hwnd, 0, up(x), up(y), up(w), up(h), 0x14) // keep z-order and activation
		roundFallback(hwnd, w, h)
		positionEdit()
		positionPersonalization()
	}
	invalid()
}
func launcherLeft(work rect, w int32) int32 {
	center := work.left + (work.right-work.left-w)/2
	prefs, gap := dpi(personWidth), dpi(12)
	group := w + gap + prefs
	if person.window != 0 && work.right-work.left >= group+2*gap &&
		min(center-work.left, work.right-center-w) < prefs+2*gap {
		return work.left + (work.right-work.left-group)/2
	}
	return center
}
func visibleResultRange() (int, int) {
	first := max(0, selection-maxVisibleRows+1)
	return first, min(len(results), first+maxVisibleRows)
}
func selectNext(d int) {
	if len(results) == 0 {
		return
	}
	selection = (selection + d + len(results)) % len(results)
	invalid()
}
func copyClipboard(s string) bool {
	b, _ := syscall.UTF16FromString(s)
	if call(user32, "OpenClipboard", hwnd) == 0 {
		return false
	}
	defer call(user32, "CloseClipboard")
	if call(user32, "EmptyClipboard") == 0 {
		return false
	}
	h := call(kernel32, "GlobalAlloc", 2, uintptr(len(b)*2))
	if h == 0 {
		return false
	}
	p := call(kernel32, "GlobalLock", h)
	if p == 0 {
		call(kernel32, "GlobalFree", h)
		return false
	}
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(p)), len(b)), b)
	call(kernel32, "GlobalUnlock", h)
	if call(user32, "SetClipboardData", 13, h) == 0 {
		call(kernel32, "GlobalFree", h)
		return false
	}
	return true
}
func execute(r result) {
	if r.Kind == "calc" {
		if copyClipboard(r.Name) {
			hideWindow()
		} else {
			notify("Буфер обмена занят.")
		}
		return
	}
	if r.Kind != "web" && r.Kind != "url" && !exists(r.Path) {
		searchErr = "Объект больше не существует. Обновите индекс из трея."
		invalid()
		return
	}
	v := call(shell32, "ShellExecuteW", hwnd, uintptr(unsafe.Pointer(u16("open"))), uintptr(unsafe.Pointer(u16(r.Path))), 0, 0, 1)
	if v <= 32 {
		searchErr = "Не удалось открыть выбранный объект."
		invalid()
		return
	}
	hideWindow()
}
func executeSelected(web bool) {
	if web {
		for i := len(results) - 1; i >= 0; i-- {
			if results[i].Kind == "web" || results[i].Kind == "url" {
				execute(results[i])
				return
			}
		}
		if q := strings.TrimSpace(query); q != "" {
			u, ok := browserURL(q)
			if !ok {
				u = "https://www.google.com/search?q=" + url.QueryEscape(q)
			}
			execute(result{Kind: "web", Name: q, Path: u})
		}
		return
	}
	if selection >= 0 && selection < len(results) {
		execute(results[selection])
	}
}
func editWndProc(h uintptr, m uint32, w, l uintptr) uintptr {
	switch m {
	case wmPaint:
		result := call(user32, "CallWindowProcW", editProc, h, uintptr(m), w, l)
		if !nativeCue && !editComposing && call(user32, "GetWindowTextLengthW", h) == 0 {
			// Comctl32 v5 keeps the native edit behavior but has no cue banner.
			var bounds rect
			call(user32, "GetClientRect", h, uintptr(unsafe.Pointer(&bounds)))
			bounds.left += dpi(2)
			dc := call(user32, "GetDC", h)
			if dc != 0 {
				drawText(dc, "Поиск по компьютеру…", bounds, editFont, colors.secondary, 0)
				call(user32, "ReleaseDC", h, dc)
			}
		}
		return result
	case wmIMEStart, wmIMEEnd:
		editComposing = m == wmIMEStart
		call(user32, "InvalidateRect", h, 0, 0)
	case wmKeydown:
		switch w {
		case vkEscape:
			hideWindow()
			return 0
		case vkUp:
			selectNext(-1)
			return 0
		case vkDown:
			selectNext(1)
			return 0
		case vkReturn:
			executeSelected(keyDown(vkControl))
			return 0
		}
	case wmChar:
		if w == vkReturn || w == vkEscape {
			return 0
		}
	}
	return call(user32, "CallWindowProcW", editProc, h, uintptr(m), w, l)
}
func wndProc(h uintptr, m uint32, w, l uintptr) uintptr {
	if taskbarCreated != 0 && uintptr(m) == taskbarCreated {
		trayAdded = false
		addTray()
		return 0
	}
	switch m {
	case wmReveal:
		if !visible {
			showWindow()
		}
		return 0
	case wmHotkey:
		showWindow()
		return 0
	case wmActivate:
		if w&0xffff == 0 && visible && person.window == 0 && call(user32, "IsWindowVisible", h) != 0 {
			hideWindow()
		}
		return 0
	case wmSetFocus:
		if edit != 0 {
			call(user32, "SetFocus", edit)
		}
		return 0
	case wmCommand:
		if l == edit && ((w>>16)&0xffff) == 0x300 && !suppressEdit && visible {
			query = editText()
			results = nil
			clearResultIcons()
			selection = 0
			scheduleSearch()
			resize(false)
			invalid()
		}
		return 0
	case wmTimer:
		switch w {
		case idTimerSearch:
			call(user32, "KillTimer", hwnd, idTimerSearch)
			dispatchSearch()
		case idTimerAppearance:
			flushAppearance()
		}
		return 0
	case wmSettingChange, wmThemeChanged, wmComposition:
		applyAppearance()
		return 0
	case wmDPIChanged:
		newScale := int32(w & 0xffff)
		if visible && newScale != 0 && newScale != scale {
			suggested := (*rect)(unsafe.Pointer(l))
			p := uintptr(uint32(suggested.left)) | uintptr(uint64(uint32(suggested.top))<<32)
			launcherWork = monitorWork(call(user32, "MonitorFromPoint", p, 2))
			scale = newScale
			setupFonts()
			resize(true)
			layoutPersonalization()
		}
		return 0
	case wmResults:
		pendingMu.Lock()
		resp := pending
		pendingMu.Unlock()
		if visible && resp.gen == generation.Load() {
			results = resp.r
			selection = 0
			requestResultIcons(resp.gen, results)
			if resp.err != nil {
				searchErr = "Часть индекса недоступна."
			}
			resize(false)
			invalid()
		}
		return 0
	case wmIcons:
		applyResultIcons()
		return 0
	case wmIndex:
		if visible {
			invalid()
		}
		return 0
	case wmPublished:
		if visible {
			invalid()
			if strings.TrimSpace(query) != "" {
				scheduleSearch()
			}
		}
		return 0
	case wmCtlColorEdit:
		call(gdi32, "SetTextColor", w, colors.primary)
		call(gdi32, "SetBkColor", w, colors.field)
		return bgBrush
	case wmErase:
		return 1
	case wmPaint:
		paint(h)
		return 0
	case wmLButtonDown:
		p := lparamPoint(l)
		if p.y >= dpi(26) && p.y < dpi(64) && p.x >= width-dpi(71) && p.x < width-dpi(24) {
			hideWindow()
			return 0
		}
		from, to := visibleResultRange()
		i := from + int((p.y-dpi(resultsStart))/dpi(resultHeight))
		if p.x >= dpi(14) && p.x < width-dpi(14) && p.y >= dpi(resultsStart) && i >= from && i < to {
			selection = i
			executeSelected(false)
		}
		return 0
	case wmTray:
		switch l & 0xffff {
		case 0x0202:
			if !visible {
				showWindow()
			} else {
				hideWindow()
			}
		case wmRButtonUp:
			trayMenu()
		}
		return 0
	case wmClose:
		hideWindow()
		return 0
	case wmEndSession:
		if w != 0 {
			call(user32, "DestroyWindow", h)
		}
		return 0
	case wmDeviceChange:
		if indexer != nil && (w == 0x8000 || w == 0x8004) && l != 0 {
			header := (*[3]uint32)(unsafe.Pointer(l))
			if header[0] >= 12 && header[1] == 2 { // DBT_DEVTYP_VOLUME
				indexer.requestRefresh()
			}
		}
		return 1
	case wmDestroy:
		shutdown.Store(true)
		visible = false
		closePersonalization()
		flushAppearance()
		clearResultIcons()
		discardPendingIcons()
		call(user32, "UnregisterHotKey", h, 1)
		if trayAdded {
			call(shell32, "Shell_NotifyIconW", nimDelete, uintptr(unsafe.Pointer(&trayData)))
		}
		for _, o := range []uintptr{bgBrush, mainFont, smallFont, editFont, boldFont} {
			if o != 0 {
				call(gdi32, "DeleteObject", o)
			}
		}
		call(user32, "PostQuitMessage", 0)
		return 0
	}
	return call(user32, "DefWindowProcW", h, uintptr(m), w, l)
}

func addTray() {
	trayData = notifyIcon{size: uint32(unsafe.Sizeof(notifyIcon{})), hwnd: hwnd, id: 1, flags: 1 | 2 | 4, callback: wmTray, icon: nativeIcon}
	b, _ := syscall.UTF16FromString("Needle — поиск")
	copy(trayData.tip[:], b)
	trayAdded = call(shell32, "Shell_NotifyIconW", nimAdd, uintptr(unsafe.Pointer(&trayData))) != 0
}

const runKey = "Software\\Microsoft\\Windows\\CurrentVersion\\Run"

func startupEnabled() bool {
	var key uintptr
	if call(advapi32, "RegOpenKeyExW", ^uintptr(0x7ffffffe), uintptr(unsafe.Pointer(u16(runKey))), 0, 0x1, uintptr(unsafe.Pointer(&key))) != 0 {
		return false
	}
	defer call(advapi32, "RegCloseKey", key)
	return call(advapi32, "RegQueryValueExW", key, uintptr(unsafe.Pointer(u16("Needle"))), 0, 0, 0, 0) == 0
}
func toggleStartup() {
	var key uintptr
	if call(advapi32, "RegOpenKeyExW", ^uintptr(0x7ffffffe), uintptr(unsafe.Pointer(u16(runKey))), 0, 0x2, uintptr(unsafe.Pointer(&key))) != 0 {
		notify("Не удалось изменить автозапуск.")
		return
	}
	defer call(advapi32, "RegCloseKey", key)
	var v uintptr
	if startupEnabled() {
		v = call(advapi32, "RegDeleteValueW", key, uintptr(unsafe.Pointer(u16("Needle"))))
	} else {
		exe, e := os.Executable()
		if e != nil {
			return
		}
		b, _ := syscall.UTF16FromString("\"" + exe + "\" --background")
		v = call(advapi32, "RegSetValueExW", key, uintptr(unsafe.Pointer(u16("Needle"))), 0, 1, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)*2))
	}
	if v != 0 {
		notify("Не удалось изменить автозапуск.")
	}
}
func trayMenu() {
	menu := call(user32, "CreatePopupMenu")
	if menu == 0 {
		return
	}
	defer call(user32, "DestroyMenu", menu)
	call(user32, "AppendMenuW", menu, 0, idSearch, uintptr(unsafe.Pointer(u16("Открыть поиск"))))
	call(user32, "AppendMenuW", menu, 0, idPersonalize, uintptr(unsafe.Pointer(u16("Персонализация"))))
	flags := uintptr(0)
	if scanning.Load() {
		flags = 1
	}
	call(user32, "AppendMenuW", menu, flags, idRefresh, uintptr(unsafe.Pointer(u16("Обновить индекс"))))
	flags = 0
	if startupEnabled() {
		flags = 8
	}
	call(user32, "AppendMenuW", menu, flags, idStartup, uintptr(unsafe.Pointer(u16("Запускать с Windows"))))
	call(user32, "AppendMenuW", menu, 0x800, 0, 0)
	call(user32, "AppendMenuW", menu, 0, idExit, uintptr(unsafe.Pointer(u16("Выход"))))
	var p point
	call(user32, "GetCursorPos", uintptr(unsafe.Pointer(&p)))
	call(user32, "SetForegroundWindow", hwnd)
	cmd := call(user32, "TrackPopupMenu", menu, 0x100|0x2, up(p.x), up(p.y), 0, hwnd, 0)
	call(user32, "PostMessageW", hwnd, 0, 0, 0)
	switch cmd {
	case idSearch:
		if !visible {
			showWindow()
		}
	case idRefresh:
		indexer.requestRefresh()
	case idStartup:
		toggleStartup()
	case idPersonalize:
		openPersonalization()
	case idExit:
		call(user32, "DestroyWindow", hwnd)
	}
}

// GDI drawing uses a single double-buffered surface, no UI framework.
func fill(dc uintptr, r rect, c uintptr) {
	brush := call(gdi32, "CreateSolidBrush", c)
	call(user32, "FillRect", dc, uintptr(unsafe.Pointer(&r)), brush)
	call(gdi32, "DeleteObject", brush)
}
func drawText(dc uintptr, s string, r rect, f, c, flags uintptr) {
	old := call(gdi32, "SelectObject", dc, f)
	call(gdi32, "SetBkMode", dc, 1)
	call(gdi32, "SetTextColor", dc, c)
	p := u16(s)
	if p != nil {
		call(user32, "DrawTextW", dc, uintptr(unsafe.Pointer(p)), ^uintptr(0), uintptr(unsafe.Pointer(&r)), flags|0x20|0x4|0x8000|0x800)
	}
	if old != 0 && old != ^uintptr(0) {
		call(gdi32, "SelectObject", dc, old)
	}
}
func round(dc uintptr, r rect, c uintptr, radius int32) {
	brush := call(gdi32, "CreateSolidBrush", c)
	old := call(gdi32, "SelectObject", dc, brush)
	pen := call(gdi32, "GetStockObject", 8)
	oldP := call(gdi32, "SelectObject", dc, pen)
	call(gdi32, "RoundRect", dc, up(r.left), up(r.top), up(r.right), up(r.bottom), up(radius), up(radius))
	call(gdi32, "SelectObject", dc, old)
	call(gdi32, "SelectObject", dc, oldP)
	call(gdi32, "DeleteObject", brush)
}
func stroke(dc uintptr, c uintptr, w int32, fn func()) {
	pen := call(gdi32, "CreatePen", 0, up(w), c)
	old := call(gdi32, "SelectObject", dc, pen)
	nullBrush := call(gdi32, "GetStockObject", 5)
	oldB := call(gdi32, "SelectObject", dc, nullBrush)
	fn()
	call(gdi32, "SelectObject", dc, old)
	call(gdi32, "SelectObject", dc, oldB)
	call(gdi32, "DeleteObject", pen)
}
func pathLine(dc uintptr, x1, y1, x2, y2 int32) {
	call(gdi32, "MoveToEx", dc, up(x1), up(y1), 0)
	call(gdi32, "LineTo", dc, up(x2), up(y2))
}
func ellipse(dc uintptr, x1, y1, x2, y2 int32) {
	call(gdi32, "Ellipse", dc, up(x1), up(y1), up(x2), up(y2))
}
func rectangle(dc uintptr, x1, y1, x2, y2 int32) {
	call(gdi32, "Rectangle", dc, up(x1), up(y1), up(x2), up(y2))
}
func iconAt(dc uintptr, kind string, x, y int32, c uintptr) {
	unit := func(v int32) int32 { return dpi(v) }
	xx := func(v int32) int32 { return x + unit(v) }
	yy := func(v int32) int32 { return y + unit(v) }
	ln := func(a, b, e, f int32) { pathLine(dc, xx(a), yy(b), xx(e), yy(f)) }
	stroke(dc, c, dpi(2), func() {
		switch kind {
		case "search":
			ellipse(dc, xx(2), yy(2), xx(19), yy(19))
			ln(16, 16, 24, 24)
		case "folder":
			ln(2, 7, 10, 7)
			ln(10, 7, 13, 10)
			ln(13, 10, 24, 10)
			ln(24, 10, 24, 22)
			ln(24, 22, 2, 22)
			ln(2, 22, 2, 7)
		case "app":
			rectangle(dc, xx(3), yy(3), xx(23), yy(23))
			ln(3, 9, 23, 9)
			ln(7, 6, 9, 6)
		case "web", "url":
			ellipse(dc, xx(2), yy(2), xx(24), yy(24))
			ellipse(dc, xx(8), yy(2), xx(18), yy(24))
			ln(2, 13, 24, 13)
		case "calc":
			rectangle(dc, xx(5), yy(2), xx(21), yy(24))
			ln(8, 8, 18, 8)
			ln(9, 14, 12, 14)
			ln(14, 14, 17, 14)
			ln(9, 19, 12, 19)
			ln(14, 19, 17, 19)
		default:
			ln(5, 2, 16, 2)
			ln(16, 2, 22, 8)
			ln(22, 8, 22, 24)
			ln(22, 24, 5, 24)
			ln(5, 24, 5, 2)
			ln(16, 2, 16, 8)
			ln(16, 8, 22, 8)
			ln(9, 13, 18, 13)
			ln(9, 18, 18, 18)
		}
	})
}
func resultSubtitle(r result) string {
	switch r.Kind {
	case "web":
		return "Искать в браузере (Google)"
	case "url":
		return "Открыть сайт в браузере"
	case "calc":
		return "Enter — копировать результат"
	case "app":
		return "Приложение  ·  " + r.Path
	case "folder":
		return "Папка  ·  " + r.Path
	default:
		return r.Path
	}
}
func paint(h uintptr) {
	paintSurface(h, glass, paintLauncher)
}

func paintSurface(h uintptr, alpha bool, draw func(uintptr, rect)) {
	var ps paintStruct
	dc := call(user32, "BeginPaint", h, uintptr(unsafe.Pointer(&ps)))
	if dc == 0 {
		return
	}
	defer call(user32, "EndPaint", h, uintptr(unsafe.Pointer(&ps)))
	var rc rect
	call(user32, "GetClientRect", h, uintptr(unsafe.Pointer(&rc)))
	if rc.right <= 0 || rc.bottom <= 0 {
		return
	}
	mem := call(gdi32, "CreateCompatibleDC", dc)
	var bmp uintptr
	var pixels *uint32
	if alpha {
		info := struct {
			size          uint32
			width, height int32
			planes, bits  uint16
			metadata      [6]uint32
		}{size: 40, width: rc.right, height: -rc.bottom, planes: 1, bits: 32}
		bmp = call(gdi32, "CreateDIBSection", dc, uintptr(unsafe.Pointer(&info)), 0,
			uintptr(unsafe.Pointer(&pixels)), 0, 0)
	} else {
		bmp = call(gdi32, "CreateCompatibleBitmap", dc, up(rc.right), up(rc.bottom))
	}
	if mem == 0 || bmp == 0 {
		if bmp != 0 {
			call(gdi32, "DeleteObject", bmp)
		}
		if mem != 0 {
			call(gdi32, "DeleteDC", mem)
		}
		return
	}
	old := call(gdi32, "SelectObject", mem, bmp)
	defer func() {
		call(gdi32, "SelectObject", mem, old)
		call(gdi32, "DeleteObject", bmp)
		call(gdi32, "DeleteDC", mem)
	}()
	draw(mem, rc)
	if pixels != nil {
		// GDI does not maintain alpha. Keep the unpainted glass transparent
		// while giving painted controls and text an opaque alpha channel.
		call(gdi32, "GdiFlush")
		data := unsafe.Slice(pixels, int(rc.right)*int(rc.bottom))
		field := uint32(colors.field)
		fieldRGB := (field&0xff)<<16 | field&0xff00 | field>>16
		inputEnd := int(dpi(73)) * int(rc.right)
		for i, pixel := range data {
			rgb := pixel & 0xffffff
			if i < inputEnd && rgb == fieldRGB {
				// Blend the well the same way as the native EDIT child.
				data[i] = rgb
			} else if rgb != 0 {
				data[i] = pixel | 0xff000000
			}
		}
	}
	call(gdi32, "BitBlt", dc, 0, 0, up(rc.right), up(rc.bottom), mem, 0, 0, 0x00CC0020)
}

func paintLauncher(mem uintptr, rc rect) {
	surface := colors.background
	if glass {
		surface = 0
	}
	fill(mem, rc, surface)
	round(mem, rect{dpi(17), dpi(15), rc.right - dpi(17), dpi(73)}, colors.border, dpi(19))
	round(mem, rect{dpi(18), dpi(16), rc.right - dpi(18), dpi(72)}, colors.field, dpi(18))
	iconAt(mem, "search", dpi(31), dpi(31), colors.highlight)
	key := rect{rc.right - dpi(67), dpi(30), rc.right - dpi(29), dpi(56)}
	round(mem, key, colors.selected, dpi(9))
	drawText(mem, "Esc", key, smallFont, colors.secondary, 1)
	first, end := visibleResultRange()
	for i := first; i < end; i++ {
		r := results[i]
		y := dpi(resultsStart) + int32(i-first)*dpi(resultHeight)
		if i == selection {
			round(mem, rect{dpi(16), y, rc.right - dpi(16), y + dpi(50)}, colors.selected, dpi(13))
		}
		round(mem, rect{dpi(26), y + dpi(8), dpi(62), y + dpi(44)}, colors.field, dpi(10))
		if !drawResultIcon(mem, i, dpi(31), y+dpi(13), dpi(26)) {
			iconAt(mem, r.Kind, dpi(31), y+dpi(13), colors.highlight)
		}
		f := mainFont
		if i == selection {
			f = boldFont
		}
		drawText(mem, r.Name, rect{dpi(75), y + dpi(4), rc.right - dpi(55), y + dpi(28)}, f, colors.primary, 0)
		drawText(mem, resultSubtitle(r), rect{dpi(75), y + dpi(26), rc.right - dpi(54), y + dpi(47)}, smallFont, colors.secondary, 0)
		if i == selection {
			drawText(mem, "↵", rect{rc.right - dpi(52), y, rc.right - dpi(22), y + dpi(50)}, mainFont, colors.highlight, 1)
		}
	}
	footer := rc.bottom - dpi(footerHeight)
	fill(mem, rect{dpi(22), footer, rc.right - dpi(22), footer + 1}, colors.border)
	status := hotkeyName
	if scanning.Load() {
		status = "Проверка индекса"
		if count := scanCount.Load(); count > 0 {
			status = fmt.Sprintf("Индексация · %s", groupNumber(count))
		}
	} else if searchErr != "" {
		status = searchErr
	} else if st, _ := indexStatus.Load().(string); st != "" && len(results) == 0 {
		status = st
	} else if !indexed.Load() {
		status = "Индекс пока не готов"
	} else if len(results) == 0 && strings.TrimSpace(query) != "" {
		status = "Поиск…"
	}
	drawText(mem, status, rect{dpi(23), footer, rc.right - dpi(209), rc.bottom}, smallFont, colors.secondary, 0)
	drawText(mem, "↑ ↓  Выбрать     Enter  Открыть", rect{rc.right - dpi(206), footer, rc.right - dpi(23), rc.bottom}, smallFont, colors.secondary, 2)
}
