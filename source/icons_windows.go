package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"
)

type iconRequest struct {
	gen  uint64
	rows []result
}

type iconResponse struct {
	gen   uint64
	icons []uintptr
}

var (
	iconQueue   = make(chan iconRequest, 1)
	iconMu      sync.Mutex
	loadedIcons iconResponse
	resultIcons []uintptr // accessed on the Win32 thread
)

func releaseIcons(icons []uintptr) {
	for _, icon := range icons {
		if icon != 0 {
			call(user32, "DestroyIcon", icon)
		}
	}
}

func clearResultIcons() {
	releaseIcons(resultIcons)
	resultIcons = nil
}

func discardPendingIcons() {
	iconMu.Lock()
	releaseIcons(loadedIcons.icons)
	loadedIcons = iconResponse{}
	iconMu.Unlock()
}

func requestResultIcons(gen uint64, results []result) {
	clearResultIcons()
	req := iconRequest{gen, append([]result(nil), results...)}
	select {
	case <-iconQueue:
	default:
	}
	iconQueue <- req
}

func applyResultIcons() {
	iconMu.Lock()
	res := loadedIcons
	loadedIcons = iconResponse{}
	iconMu.Unlock()
	if !visible || generation.Load() != res.gen {
		releaseIcons(res.icons)
		return
	}
	clearResultIcons()
	resultIcons = res.icons
	invalid()
}

func iconWorker() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ole32 := systemDLL("ole32.dll")
	if int32(call(ole32, "CoInitializeEx", 0, 2)) < 0 {
		return
	}
	defer call(ole32, "CoUninitialize")
	for req := range iconQueue {
		if shutdown.Load() || generation.Load() != req.gen {
			continue
		}
		icons := make([]uintptr, len(req.rows))
		for i, row := range req.rows {
			if shutdown.Load() || generation.Load() != req.gen {
				break
			}
			icons[i] = shellIcon(row)
		}
		iconMu.Lock()
		if shutdown.Load() || generation.Load() != req.gen {
			releaseIcons(icons)
		} else {
			releaseIcons(loadedIcons.icons)
			loadedIcons = iconResponse{req.gen, icons}
			post(wmIcons)
		}
		iconMu.Unlock()
	}
}

type shellFileInfo struct {
	icon        uintptr
	index, attr uint32
	displayName [260]uint16
	typeName    [80]uint16
}

func getShellIcon(path string, attributes, flags uintptr) uintptr {
	var info shellFileInfo
	if call(shell32, "SHGetFileInfoW", uintptr(unsafe.Pointer(u16(path))), attributes,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), flags|0x100) == 0 {
		return 0
	}
	return info.icon
}

func shellIcon(row result) uintptr {
	switch row.Kind {
	case "folder":
		return getShellIcon("folder", 0x10, 0x10) // generic Explorer folder
	case "app", "file":
		ext := strings.ToLower(filepath.Ext(row.Path))
		switch ext {
		case ".exe", ".lnk", ".ico", ".url":
			// Applications and shortcuts can each have an individual icon.
			if i := getShellIcon(row.Path, 0, 0); i != 0 {
				return i
			}
		}
		// Looking up an association by extension avoids opening documents.
		return getShellIcon("file"+ext, 0x80, 0x10)
	}
	return 0
}

func drawResultIcon(dc uintptr, row int, x, y, size int32) bool {
	if row >= len(resultIcons) || resultIcons[row] == 0 {
		return false
	}
	return call(user32, "DrawIconEx", dc, up(x), up(y), resultIcons[row], up(size), up(size), 0, 0, 3) != 0
}
