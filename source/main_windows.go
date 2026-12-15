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
	"time"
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
	wmDestroy      = 0x0002
	wmActivate     = 0x0006
	wmSetFocus     = 0x0007
	wmPaint        = 0x000F
	wmClose        = 0x0010
	wmErase        = 0x0014
	wmCommand      = 0x0111
	wmTimer        = 0x0113
	wmCtlColorEdit = 0x0133
	wmHotkey       = 0x0312
	wmKeydown      = 0x0100
	wmChar         = 0x0102
	wmLButtonDown  = 0x0201
	wmRButtonUp    = 0x0205
	wmApp          = 0x8000
	wmTray         = wmApp + 1
	wmResults      = wmApp + 2
	wmIndex        = wmApp + 3
	wmReveal       = wmApp + 4
	wmPublished    = wmApp + 5
	wsPopup        = 0x80000000
	wsChild        = 0x40000000
	wsVisible      = 0x10000000
	wsClipChildren = 0x02000000
	wsExToolWindow = 0x80
	wsExTopmost    = 0x8
	emSetMargins   = 0x00D3
	emSetCueBanner = 0x1501
	emSetSel       = 0x00B1
	vkEscape       = 0x1B
	vkReturn       = 0x0D
	vkUp           = 0x26
	vkDown         = 0x28
	nimAdd         = 0
	nimDelete      = 2
	idSearch       = 1
	idRefresh      = 2
	idExit         = 3
	idStartup      = 4
	idTimerSearch  = 1
	idTimerRefresh = 2
)

var (
	hwnd, edit, instance, editProc                   uintptr
	bgBrush, mainFont, smallFont, editFont, boldFont uintptr
	titleClass                                             = u16("NeedleNativeSearchWindowV1")
	scale                                            int32 = 96
	width                                            int32 = 680
	windowHeight                                     int32 = 150
	visible                                          bool
	selection                                        int
	results                                          []result
	query                                            string
	searchErr                                        string
	hotkeyName                                       = "Alt + Space"
	indexDir, appsIndex, filesIndex                  string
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
	taskbarCreated                                   uintptr
)

var maxVisibleRows = 9
var workBottom int32

type searchRequest struct {
	gen uint64
	q   string
}
type searchResponse struct {
	gen uint64
	r   []result
	err error
}

var (
	bg        = color(21, 24, 29)
	panel     = color(33, 39, 47)
	line      = color(42, 49, 59)
	textColor = color(237, 241, 245)
	muted     = color(151, 164, 179)
	accent    = color(97, 224, 190)
)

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
	bgBrush = call(gdi32, "CreateSolidBrush", bg)
	// EDIT is native: keyboard layouts, IME, clipboard and accessibility.
	edit = call(user32, "CreateWindowExW", 0, uintptr(unsafe.Pointer(u16("EDIT"))), uintptr(unsafe.Pointer(u16(""))), wsChild|wsVisible|0x80, 60, 20, 540, 32, hwnd, 100, instance, 0)
	if edit == 0 {
		notify("Не удалось создать строку поиска.")
		return
	}
	editProc = call(user32, "SetWindowLongPtrW", edit, up(-4), syscall.NewCallback(editWndProc))
	call(user32, "SendMessageW", edit, 0xC5, 512, 0) // limit input size
	call(user32, "SendMessageW", edit, emSetMargins, 3, 0)
	call(user32, "SendMessageW", edit, emSetCueBanner, 1, uintptr(unsafe.Pointer(u16("Поиск по компьютеру…"))))
	// Native Windows 11 corner preference; harmlessly ignored on older builds.
	if p := dwmapi.NewProc("DwmSetWindowAttribute"); p.Find() == nil {
		v := uint32(2)
		p.Call(hwnd, 33, uintptr(unsafe.Pointer(&v)), 4)
	}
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
	go searchWorker()
	startIndex(!indexed.Load())
	// Cached index is available immediately. Refresh on startup and once per hour.
	call(user32, "SetTimer", hwnd, idTimerRefresh, 60*60*1000, 0)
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
	name := strings.ToLower(d.Name())
	switch name {
	case "$recycle.bin", "system volume information", "windows", "$windows.~bt", "$windows.~ws", "programdata", "appdata", "windowsapps", "$winreagent", "recovery", "config.msi", ".git", "node_modules", ".cache", ".venv", "__pycache__":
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
func skipApp(path string, d fs.DirEntry) bool { return d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 }
func publish(path string, roots []indexRoot, skip func(string, fs.DirEntry) bool, onProgress func(int)) (indexStats, error) {
	tmp := path + ".tmp"
	f, e := os.Create(tmp)
	if e != nil {
		return indexStats{}, e
	}
	stats, e := writeIndex(f, roots, skip, shutdown.Load, onProgress)
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		os.Remove(tmp)
		return stats, e
	}
	// An active search may be reading the old snapshot. Replace atomically, retry on sharing errors.
	for i := 0; i < 30; i++ {
		e = os.Rename(tmp, path)
		if e == nil {
			return stats, nil
		}
		if shutdown.Load() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	os.Remove(tmp)
	return stats, e
}
func startIndex(initial bool) {
	if !scanning.CompareAndSwap(false, true) {
		return
	}
	scanCount.Store(0)
	indexStatus.Store("")
	post(wmIndex)
	go func() {
		// Lower indexer I/O priority via background thread mode, when supported.
		runtime.LockOSThread()
		thread := call(kernel32, "GetCurrentThread")
		changed := call(kernel32, "SetThreadPriority", thread, 0x00010000) != 0
		defer func() {
			if changed {
				call(kernel32, "SetThreadPriority", thread, 0x00020000)
			}
			runtime.UnlockOSThread()
		}()
		_, appErr := publish(appsIndex, appRoots(), skipApp, nil)
		if appErr == nil {
			post(wmPublished)
		}
		stats, e := publish(filesIndex, fixedRoots(), skipEntry, func(n int) { scanCount.Store(int64(n)); post(wmIndex) })
		scanCount.Store(int64(stats.Count))
		if e == nil {
			indexed.Store(true)
			indexStatus.Store(fmt.Sprintf("Индекс: %s объектов", groupNumber(int64(stats.Count))))
		} else if !shutdown.Load() {
			indexStatus.Store("Не удалось обновить индекс")
		}
		scanning.Store(false)
		post(wmPublished)
		// Release unused heap pages back to the OS after the one-time directory walk.
		if !shutdown.Load() {
			debug.FreeOSMemory()
		}
	}()
	_ = initial
}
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
		r, e := makeResults([]string{appsIndex, filesIndex}, req.q, cancel)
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
	mi := monitorInfo{size: uint32(unsafe.Sizeof(monitorInfo{}))}
	if call(user32, "GetMonitorInfoW", mon, uintptr(unsafe.Pointer(&mi))) == 0 {
		call(user32, "SystemParametersInfoW", 0x30, 0, uintptr(unsafe.Pointer(&mi.work)), 0)
	}
	// Move first so per-monitor DPI calculation is correct.
	call(user32, "SetWindowPos", hwnd, 0, up(mi.work.left+20), up(mi.work.top+20), 0, 0, 0x15)
	if p := user32.NewProc("GetDpiForWindow"); p.Find() == nil {
		d, _, _ := p.Call(hwnd)
		if d >= 96 && d <= 384 {
			scale = int32(d)
		}
	}
	setupFonts()
	width = dpi(680)
	if max := mi.work.right - mi.work.left - dpi(32); width > max && max > dpi(300) {
		width = max
	}
	visible = true
	results = nil
	selection = 0
	query = ""
	searchErr = ""
	suppressEdit = true
	call(user32, "SetWindowTextW", edit, uintptr(unsafe.Pointer(u16(""))))
	suppressEdit = false
	windowHeight = dpi(146)
	x := mi.work.left + (mi.work.right-mi.work.left-width)/2
	y := mi.work.top + (mi.work.bottom-mi.work.top)/5
	workBottom = mi.work.bottom
	maxVisibleRows = int((workBottom - y - dpi(134)) / dpi(54))
	if maxVisibleRows < 2 {
		maxVisibleRows = 2
	}
	if maxVisibleRows > 9 {
		maxVisibleRows = 9
	}
	call(user32, "SetWindowPos", hwnd, ^uintptr(0), up(x), up(y), up(width), up(windowHeight), 0x0040)
	positionEdit()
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
	generation.Add(1)
	call(user32, "KillTimer", hwnd, idTimerSearch)
	call(user32, "ShowWindow", hwnd, 0)
	results = nil
	query = ""
	selection = 0
}
func setupFonts() {
	old := []uintptr{mainFont, smallFont, editFont, boldFont}
	font := func(size int32, weight uintptr) uintptr {
		return call(gdi32, "CreateFontW", up(-dpi(size)), 0, 0, 0, weight, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(u16("Segoe UI"))))
	}
	mainFont = font(16, 400)
	smallFont = font(12, 400)
	editFont = font(24, 400)
	boldFont = font(16, 600)
	call(user32, "SendMessageW", edit, 0x30, editFont, 1)
	for _, f := range old {
		if f != 0 {
			call(gdi32, "DeleteObject", f)
		}
	}
}
func positionEdit() {
	call(user32, "MoveWindow", edit, up(dpi(57)), up(dpi(20)), up(width-dpi(120)), up(dpi(35)), 1)
}
func resize(_ bool) {
	if !visible {
		return
	}
	h := dpi(76 + 44 + 54*int32(len(results)))
	if len(results) == 0 {
		h = dpi(146)
	}
	if h != windowHeight {
		windowHeight = h
		call(user32, "SetWindowPos", hwnd, 0, 0, 0, up(width), up(h), 0x16)
	}
	positionEdit()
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
			executeSelected(call(user32, "GetKeyState", 0x11)&0x8000 != 0)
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
		if w&0xffff == 0 && visible {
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
		case idTimerRefresh:
			if !visible {
				startIndex(false)
			}
		}
		return 0
	case wmResults:
		pendingMu.Lock()
		resp := pending
		pendingMu.Unlock()
		if visible && resp.gen == generation.Load() {
			results = resp.r
			if len(results) > maxVisibleRows {
				last := results[len(results)-1]
				results = append(results[:maxVisibleRows-1], last)
			}
			selection = 0
			if resp.err != nil {
				searchErr = "Часть индекса недоступна."
			}
			resize(false)
			invalid()
		}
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
		call(gdi32, "SetTextColor", w, textColor)
		call(gdi32, "SetBkColor", w, bg)
		return bgBrush
	case wmErase:
		return 1
	case wmPaint:
		paint(h)
		return 0
	case wmLButtonDown:
		p := lparamPoint(l)
		if p.y < dpi(72) && p.x > width-dpi(64) {
			hideWindow()
			return 0
		}
		i := int((p.y - dpi(76)) / dpi(54))
		if p.y >= dpi(76) && i >= 0 && i < len(results) {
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
	case wmDestroy:
		shutdown.Store(true)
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
		startIndex(false)
	case idStartup:
		toggleStartup()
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
	call(gdi32, "SelectObject", dc, f)
	call(gdi32, "SetBkMode", dc, 1)
	call(gdi32, "SetTextColor", dc, c)
	p := u16(s)
	if p != nil {
		call(user32, "DrawTextW", dc, uintptr(unsafe.Pointer(p)), ^uintptr(0), uintptr(unsafe.Pointer(&r)), flags|0x20|0x4|0x8000|0x800)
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
	bmp := call(gdi32, "CreateCompatibleBitmap", dc, up(rc.right), up(rc.bottom))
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
	fill(mem, rc, bg)
	iconAt(mem, "search", dpi(20), dpi(23), accent)
	round(mem, rect{rc.right - dpi(57), dpi(23), rc.right - dpi(17), dpi(49)}, panel, dpi(8))
	drawText(mem, "Esc", rect{rc.right - dpi(57), dpi(23), rc.right - dpi(17), dpi(49)}, smallFont, muted, 1)
	fill(mem, rect{dpi(16), dpi(72), rc.right - dpi(16), dpi(73)}, line)
	if len(results) == 0 {
		hint := "Файлы, папки, программы или выражение"
		if strings.TrimSpace(query) != "" {
			hint = "Поиск…"
		}
		drawText(mem, hint, rect{dpi(22), dpi(81), rc.right - dpi(20), dpi(108)}, mainFont, muted, 0)
	}
	for i, r := range results {
		y := dpi(76) + int32(i)*dpi(54)
		if i == selection {
			round(mem, rect{dpi(10), y, rc.right - dpi(10), y + dpi(51)}, panel, dpi(12))
			round(mem, rect{dpi(12), y + dpi(10), dpi(15), y + dpi(41)}, accent, dpi(3))
		}
		c := muted
		if i == selection {
			c = accent
		}
		iconAt(mem, r.Kind, dpi(26), y+dpi(12), c)
		f := mainFont
		if i == selection {
			f = boldFont
		}
		drawText(mem, r.Name, rect{dpi(65), y + dpi(4), rc.right - dpi(56), y + dpi(28)}, f, textColor, 0)
		drawText(mem, resultSubtitle(r), rect{dpi(65), y + dpi(27), rc.right - dpi(56), y + dpi(47)}, smallFont, muted, 0)
		if i == selection {
			drawText(mem, "↵", rect{rc.right - dpi(48), y, rc.right - dpi(18), y + dpi(50)}, mainFont, accent, 1)
		}
	}
	footer := rc.bottom - dpi(41)
	fill(mem, rect{dpi(16), footer, rc.right - dpi(16), footer + 1}, line)
	status := hotkeyName + "   ·   ↑ ↓   ·   Enter"
	if scanning.Load() {
		status = fmt.Sprintf("Индексация · %s", groupNumber(scanCount.Load()))
	} else if searchErr != "" {
		status = searchErr
	} else if st, _ := indexStatus.Load().(string); st != "" && len(results) == 0 {
		status = st
	} else if !indexed.Load() {
		status = "Индекс пока не готов"
	}
	drawText(mem, status, rect{dpi(20), footer + 1, rc.right - dpi(115), rc.bottom - dpi(1)}, smallFont, muted, 0)
	drawText(mem, "NEEDLE", rect{rc.right - dpi(100), footer, rc.right - dpi(18), rc.bottom}, smallFont, accent, 2)
	call(gdi32, "BitBlt", dc, 0, 0, up(rc.right), up(rc.bottom), mem, 0, 0, 0x00CC0020)
}
