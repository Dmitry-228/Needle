package main

import (
	"encoding/binary"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

const notifyEnumDir = syscall.Errno(1022)

var overlappedResult = kernel32.NewProc("GetOverlappedResult")

func parseDirectoryChanges(root string, data []byte, visit func(string)) bool {
	for len(data) >= 12 {
		next := int(binary.LittleEndian.Uint32(data))
		n := int(binary.LittleEndian.Uint32(data[8:12]))
		if n == 0 || n%2 != 0 || n > len(data)-12 ||
			next != 0 && (next < 12+n || next > len(data)-12 || next%4 != 0) {
			return false
		}
		name := make([]uint16, n/2)
		for i := range name {
			name[i] = binary.LittleEndian.Uint16(data[12+i*2:])
		}
		relative := string(utf16.Decode(name))
		if filepath.IsLocal(relative) && !strings.ContainsRune(relative, 0) {
			visit(filepath.Join(root, relative))
		} else {
			return false
		}
		if next == 0 {
			return true
		}
		data = data[next:]
	}
	return false
}

// Begin the watch before reading the initial directory snapshot. On shutdown
// the overlapped request is canceled and drained before its buffer is freed.
func watchDirectory(root string, stop uintptr, ready func(bool), emit func(string, bool)) {
	started := false
	defer func() {
		if !started {
			ready(false)
		}
	}()
	h, err := syscall.CreateFile(u16(extendedPath(root)), 1, shareAll, nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return
	}
	defer syscall.CloseHandle(h)
	event := call(kernel32, "CreateEventW", 0, 1, 0, 0)
	if event == 0 {
		return
	}
	defer call(kernel32, "CloseHandle", event)
	wait := [2]uintptr{stop, event}
	buffer := new([32 * 1024]byte)
	request := new(syscall.Overlapped)
	var pin runtime.Pinner
	pin.Pin(buffer)
	pin.Pin(request)
	defer pin.Unpin()
	for {
		*request = syscall.Overlapped{HEvent: syscall.Handle(event)}
		call(kernel32, "ResetEvent", event)
		err := syscall.ReadDirectoryChanges(h, &buffer[0], uint32(len(buffer)), true, 1|2, nil, request, 0)
		if err != nil && !errors.Is(err, syscall.ERROR_IO_PENDING) {
			if started {
				emit("", true)
			}
			return
		}
		if !started {
			started = true
			ready(true)
		}
		var count uint32
		waited := call(kernel32, "WaitForMultipleObjects", 2, uintptr(unsafe.Pointer(&wait[0])), 0, 0xffffffff)
		if waited != 1 {
			_ = syscall.CancelIoEx(h, request)
			call(kernel32, "GetOverlappedResult", uintptr(h), uintptr(unsafe.Pointer(request)),
				uintptr(unsafe.Pointer(&count)), 1)
			return
		}
		ok, _, err := overlappedResult.Call(uintptr(h), uintptr(unsafe.Pointer(request)),
			uintptr(unsafe.Pointer(&count)), 0)
		if ok == 0 && !errors.Is(err, notifyEnumDir) {
			emit("", true)
			return
		}
		if ok == 0 || count == 0 || int(count) > len(buffer) ||
			!parseDirectoryChanges(root, buffer[:count], func(path string) { emit(path, false) }) {
			emit("", true)
		}
	}
}
