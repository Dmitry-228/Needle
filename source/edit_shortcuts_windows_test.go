package main

import (
	"runtime"
	"syscall"
	"testing"
	"unsafe"
)

func TestSearchEditShortcuts(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	window := call(user32, "CreateWindowExW", 0, uintptr(unsafe.Pointer(u16("EDIT"))), 0,
		wsPopup|0x80, 0, 0, 420, 40, 0, 0, call(kernel32, "GetModuleHandleW", 0), 0)
	if window == 0 {
		t.Fatal("could not create native edit control")
	}
	defer call(user32, "DestroyWindow", window)

	var original, keys [256]byte
	if call(user32, "GetKeyboardState", uintptr(unsafe.Pointer(&original[0]))) == 0 {
		t.Fatal("could not read keyboard state")
	}
	defer call(user32, "SetKeyboardState", uintptr(unsafe.Pointer(&original[0])))
	setControl := func(down bool) {
		keys[vkControl] = 0
		if down {
			keys[vkControl] = 0x80
		}
		if call(user32, "SetKeyboardState", uintptr(unsafe.Pointer(&keys[0]))) == 0 {
			t.Fatal("could not set keyboard state")
		}
	}
	setText := func(text string, first, last uintptr) {
		call(user32, "SetWindowTextW", window, uintptr(unsafe.Pointer(u16(text))))
		call(user32, "SendMessageW", window, emSetSel, first, last)
	}
	checkText := func(want string) {
		t.Helper()
		var buffer [64]uint16
		call(user32, "GetWindowTextW", window, uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
		if got := syscall.UTF16ToString(buffer[:]); got != want {
			t.Errorf("edit contains %q, want %q", got, want)
		}
	}

	const query = "первое второе третье"
	setText(query, 13, 13)
	setControl(false)
	if handleSearchShortcut(window, 'A') || handleSearchShortcut(window, vkBackspace) {
		t.Fatal("unmodified keystroke was consumed")
	}

	setControl(true)
	if handleSearchShortcut(window, 'V') {
		t.Fatal("native paste shortcut was consumed")
	}
	if !handleSearchShortcut(window, 'A') {
		t.Fatal("Ctrl+A was not handled")
	}
	if start, end := editSelection(window); start != 0 || end != 20 {
		t.Errorf("Ctrl+A selected %d:%d, want 0:20", start, end)
	}
	handleSearchShortcut(window, vkBackspace)
	checkText("")

	setText(query, 13, 13) // between the second word and the following space
	handleSearchShortcut(window, vkBackspace)
	checkText("первое  третье")
	call(user32, "SendMessageW", window, 0x00C7, 0, 0) // EM_UNDO
	checkText(query)

	setText("🔎 первое второе", 16, 16)
	handleSearchShortcut(window, vkBackspace)
	checkText("🔎 первое ")
}
