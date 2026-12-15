package main

import "unsafe"

const (
	vkBackspace  = 0x08
	vkShift      = 0x10
	vkControl    = 0x11
	vkAlt        = 0x12
	vkLeft       = 0x25
	emGetSel     = 0x00B0
	emReplaceSel = 0x00C2
)

func keyDown(key uintptr) bool {
	return call(user32, "GetKeyState", key)&0x8000 != 0
}

func editSelection(window uintptr) (start, end uintptr) {
	var first, last uint32
	call(user32, "SendMessageW", window, emGetSel, uintptr(unsafe.Pointer(&first)), uintptr(unsafe.Pointer(&last)))
	return uintptr(first), uintptr(last)
}

func handleSearchShortcut(window, key uintptr) bool {
	if key != 'A' && key != vkBackspace {
		return false
	}
	if !keyDown(vkControl) || keyDown(vkShift) || keyDown(vkAlt) {
		return false
	}
	if key == 'A' {
		call(user32, "SendMessageW", window, emSetSel, 0, ^uintptr(0))
		return true
	}
	start, end := editSelection(window)
	if start == end {
		if start == 0 {
			return true
		}
		// Use the control's own Ctrl+Left boundary, including UTF-16 offsets.
		call(user32, "SendMessageW", window, wmKeydown, vkLeft, 0x01000001)
		start, _ = editSelection(window)
		if start == end {
			return true
		}
		call(user32, "SendMessageW", window, emSetSel, start, end)
	}
	// Native replacement notifies the search window and preserves undo.
	var empty uint16
	call(user32, "SendMessageW", window, emReplaceSel, 1, uintptr(unsafe.Pointer(&empty)))
	return true
}
