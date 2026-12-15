package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const (
	fsctlQueryJournal      = 0x000900f4
	fsctlReadJournal       = 0x000900bb
	fsctlReadJournalAsUser = 0x000903ab
	journalReasons         = 0x00000100 | 0x00000200 | 0x00001000 | 0x00002000 | 0x00010000 | 0x00100000
	shareAll               = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
)

var errJournalGap = errors.New("USN journal history is unavailable")

type volumeInfo struct {
	root, id, filesystem string
}

func volumeFor(path string) volumeInfo {
	var mount, guid, filesystem [260]uint16
	if call(kernel32, "GetVolumePathNameW", uintptr(unsafe.Pointer(u16(path))),
		uintptr(unsafe.Pointer(&mount[0])), uintptr(len(mount))) == 0 {
		return volumeInfo{root: filepath.VolumeName(path) + `\`}
	}
	root := syscall.UTF16ToString(mount[:])
	var serial uint32
	call(kernel32, "GetVolumeInformationW", uintptr(unsafe.Pointer(&mount[0])), 0, 0,
		uintptr(unsafe.Pointer(&serial)), 0, 0, uintptr(unsafe.Pointer(&filesystem[0])), uintptr(len(filesystem)))
	call(kernel32, "GetVolumeNameForVolumeMountPointW", uintptr(unsafe.Pointer(&mount[0])),
		uintptr(unsafe.Pointer(&guid[0])), uintptr(len(guid)))
	fs := syscall.UTF16ToString(filesystem[:])
	id := fmt.Sprintf("%s:%s:%08x", root, fs, serial)
	if guid[0] != 0 {
		id = fmt.Sprintf("%s:%s:%08x", syscall.UTF16ToString(guid[:]), fs, serial)
	}
	return volumeInfo{root, id, fs}
}

func (v volumeInfo) reliableStamps() bool {
	return v.filesystem == "NTFS" || v.filesystem == "ReFS"
}

type journalInfo struct{ id, first, next, lowest int64 }

func (j journalInfo) covers(cp checkpoint) bool {
	return j.id == cp.journal && cp.cursor >= max(j.first, j.lowest) && cp.cursor <= j.next
}

type usnJournal struct {
	handle      syscall.Handle
	readControl uint32
}

func openJournal(v volumeInfo) (*usnJournal, journalInfo, error) {
	if v.filesystem != "NTFS" || len(v.root) != 3 {
		return nil, journalInfo{}, errJournalGap
	}
	// FILE_TRAVERSE and the unprivileged control code preserve NTFS access
	// checks. That code may omit names; replay uses the parent reference instead.
	j, info, err := probeJournal(v, 0x20, fsctlReadJournalAsUser)
	if err != nil {
		return probeJournal(v, syscall.GENERIC_READ, fsctlReadJournal)
	}
	return j, info, nil
}

func probeJournal(v volumeInfo, access, control uint32) (*usnJournal, journalInfo, error) {
	h, err := syscall.CreateFile(u16(`\\.\`+v.root[:2]), access, shareAll, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, journalInfo{}, fmt.Errorf("open NTFS volume: %w", err)
	}
	j := &usnJournal{h, control}
	info, err := j.info()
	if err != nil {
		j.close()
		return nil, journalInfo{}, fmt.Errorf("query USN: %w", err)
	}
	var scratch [8192]byte
	if _, err := j.read(info.id, info.next, scratch[:]); err != nil {
		j.close()
		return nil, journalInfo{}, fmt.Errorf("read USN: %w", err)
	}
	return j, info, nil
}

func (j *usnJournal) close() { syscall.CloseHandle(j.handle) }

func (j *usnJournal) info() (journalInfo, error) {
	var data [80]byte
	var n uint32
	err := syscall.DeviceIoControl(j.handle, fsctlQueryJournal, nil, 0, &data[0], uint32(len(data)), &n, nil)
	if err != nil {
		return journalInfo{}, err
	}
	if n < 56 || n >= 60 && (binary.LittleEndian.Uint16(data[56:]) > 2 || binary.LittleEndian.Uint16(data[58:]) < 2) {
		return journalInfo{}, errJournalGap
	}
	u64 := binary.LittleEndian.Uint64
	return journalInfo{int64(u64(data[:])), int64(u64(data[8:])), int64(u64(data[16:])), int64(u64(data[24:]))}, nil
}

func (j *usnJournal) read(id, cursor int64, data []byte) (int, error) {
	var input [48]byte // READ_USN_JOURNAL_DATA_V1
	binary.LittleEndian.PutUint64(input[:8], uint64(cursor))
	binary.LittleEndian.PutUint32(input[8:12], journalReasons)
	binary.LittleEndian.PutUint64(input[32:40], uint64(id))
	binary.LittleEndian.PutUint16(input[40:42], 2)
	binary.LittleEndian.PutUint16(input[42:44], 2)
	var n uint32
	err := syscall.DeviceIoControl(j.handle, j.readControl, &input[0], uint32(len(input)),
		&data[0], uint32(len(data)), &n, nil)
	return int(n), err
}

func journalParents(data []byte) (int64, map[uint64]struct{}, error) {
	if len(data) < 8 {
		return 0, nil, errJournalGap
	}
	next := int64(binary.LittleEndian.Uint64(data[:8]))
	parents := make(map[uint64]struct{})
	for data = data[8:]; len(data) > 0; data = data[binary.LittleEndian.Uint32(data):] {
		if len(data) < 60 {
			return 0, nil, errJournalGap
		}
		length := binary.LittleEndian.Uint32(data)
		if length < 60 || length%8 != 0 || int(length) > len(data) ||
			binary.LittleEndian.Uint16(data[4:6]) != 2 {
			return 0, nil, errJournalGap
		}
		if binary.LittleEndian.Uint32(data[40:44])&journalReasons != 0 {
			id := binary.LittleEndian.Uint64(data[16:24])
			if id != 0 {
				parents[id] = struct{}{}
			}
		}
	}
	return next, parents, nil
}

func (j *usnJournal) parentPath(id uint64) (string, error) {
	// FILE_ID_DESCRIPTOR with a 64-bit NTFS MFT file reference number.
	desc := struct {
		size, kind uint32
		id, pad    uint64
	}{size: 24, id: id}
	h, _, err := openFileByID.Call(uintptr(j.handle), uintptr(unsafe.Pointer(&desc)),
		0x80, shareAll, 0, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT)
	if h == ^uintptr(0) {
		// The ancestor's own delete/move record will reconcile its parent.
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
			return "", nil
		}
		return "", err
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	return finalPath(syscall.Handle(h))
}

func finalPath(h syscall.Handle) (string, error) {
	var small [512]uint16
	buf := small[:]
	for {
		n, _, e := finalName.Call(uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
		if n == 0 {
			return "", e
		}
		if n < uintptr(len(buf)) {
			return strings.TrimPrefix(syscall.UTF16ToString(buf[:n]), `\\?\`), nil
		}
		buf = make([]uint16, n+1)
	}
}

var finalName = kernel32.NewProc("GetFinalPathNameByHandleW")
var openFileByID = kernel32.NewProc("OpenFileById")

type directoryStamp struct{ written, changed int64 }

func directoryInfo(path string, canonical bool) (directoryStamp, string, error) {
	h, e := syscall.CreateFile(u16(extendedPath(path)), 0x80, shareAll, nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if e != nil {
		return directoryStamp{}, "", e
	}
	defer syscall.CloseHandle(h)
	var info struct {
		created, accessed, written, changed int64
		attributes, padding                 uint32
	}
	if r, _, err := fileInfoEx.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info)); r == 0 {
		return directoryStamp{}, "", err
	}
	if info.attributes&0x410 != 0x10 {
		return directoryStamp{}, "", os.ErrNotExist
	}
	stamp := directoryStamp{info.written, info.changed}
	if !canonical {
		return stamp, path, nil
	}
	name, e := finalPath(h)
	return stamp, name, e
}

var fileInfoEx = kernel32.NewProc("GetFileInformationByHandleEx")

func extendedPath(path string) string {
	if strings.HasPrefix(path, `\\?\`) || !filepath.IsAbs(path) {
		return path
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:]
	}
	return `\\?\` + path
}
