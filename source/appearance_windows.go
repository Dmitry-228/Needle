package main

import (
	"path/filepath"
	"unsafe"
)

const idTimerAppearance = 2

type palette struct {
	background, field, selected, border uintptr
	primary, secondary, highlight       uintptr
}

var (
	look              = defaultAppearance()
	colors            = themePalette(acrylic)
	glass             bool
	appearanceDirty   bool
	appearanceSaveErr bool
	dwmAttribute      = dwmapi.NewProc("DwmSetWindowAttribute")
	dwmExtend         = dwmapi.NewProc("DwmExtendFrameIntoClientArea")
	setComposition    = user32.NewProc("SetWindowCompositionAttribute")
)

func themePalette(t theme) palette {
	switch t {
	case light:
		return palette{color(247, 249, 253), color(255, 255, 255), color(229, 238, 253), color(210, 220, 234),
			color(25, 34, 51), color(77, 89, 109), color(32, 83, 171)}
	case oled:
		return palette{color(0, 0, 0), color(16, 17, 21), color(29, 34, 46), color(47, 52, 65),
			color(250, 250, 253), color(165, 173, 190), color(174, 202, 255)}
	default:
		return palette{color(21, 25, 33), color(31, 37, 49), color(43, 55, 74), color(59, 71, 92),
			color(245, 248, 255), color(180, 191, 210), color(174, 205, 255)}
	}
}

func appearancePath() string { return filepath.Join(indexDir, "appearance.json") }

func flushAppearance() {
	if !appearanceDirty {
		return
	}
	call(user32, "KillTimer", hwnd, idTimerAppearance)
	err := saveAppearance(appearancePath(), look)
	appearanceSaveErr = err != nil
	appearanceDirty = appearanceSaveErr
	personInvalidate()
}

func updateAppearance(value appearance) {
	if value == look {
		return
	}
	old := look
	look = value
	appearanceDirty = true
	appearanceSaveErr = false
	if call(user32, "SetTimer", hwnd, idTimerAppearance, 240, 0) == 0 {
		flushAppearance()
	}
	if old.Theme != look.Theme || old.Transparency != look.Transparency {
		applyAppearance()
	}
	if old.Width != look.Width {
		resize(true)
	}
	personInvalidate()
}

func applyAppearance() {
	next := themePalette(look.Theme)
	if bgBrush == 0 || next.field != colors.field {
		if brush := call(gdi32, "CreateSolidBrush", next.field); brush != 0 {
			old := bgBrush
			bgBrush = brush
			if old != 0 {
				call(gdi32, "DeleteObject", old)
			}
		}
	}
	colors = next
	refreshBackdrop()
	if person.window != 0 {
		applyFrame(person.window, false)
	}
	if visible {
		call(user32, "RedrawWindow", hwnd, 0, 0, 0x0081) // RDW_INVALIDATE | RDW_ALLCHILDREN
	}
	personInvalidate()
}

func refreshBackdrop() {
	glass = applyAcrylic(hwnd)
	applyFrame(hwnd, glass)
}

func appearanceCompositionAllowed() bool {
	if call(user32, "GetSystemMetrics", 0x1000) != 0 { // SM_REMOTESESSION
		return false
	}
	var composition uint32
	if h := call(dwmapi, "DwmIsCompositionEnabled", uintptr(unsafe.Pointer(&composition))); int32(h) < 0 || composition == 0 {
		return false
	}
	contrast := struct {
		size, flags uint32
		scheme      uintptr
	}{}
	contrast.size = uint32(unsafe.Sizeof(contrast))
	if call(user32, "SystemParametersInfoW", 0x0042, uintptr(contrast.size), uintptr(unsafe.Pointer(&contrast)), 0) != 0 &&
		contrast.flags&1 != 0 {
		return false
	}
	var enabled uint32
	var size uint32 = 4
	subkey := u16(`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`)
	value := u16("EnableTransparency")
	status := call(advapi32, "RegGetValueW", ^uintptr(0x7ffffffe), uintptr(unsafe.Pointer(subkey)),
		uintptr(unsafe.Pointer(value)), 0x10, 0, uintptr(unsafe.Pointer(&enabled)), uintptr(unsafe.Pointer(&size)))
	return status != 0 || enabled != 0
}

func applyAcrylic(window uintptr) bool {
	type accentPolicy struct{ state, flags, tint, animation uint32 }
	policy := accentPolicy{}
	wanted := visible && look.Theme == acrylic && appearanceCompositionAllowed()
	if wanted {
		// Native AccentPolicy can vary the tint alpha without fading text or icons.
		// The compositor interprets this color as AABBGGRR.
		alpha := uint32((100-look.Transparency)*255+50) / 100
		policy = accentPolicy{state: 4, flags: 2, tint: alpha<<24 | uint32(color(24, 30, 43))}
	}
	procedure := setComposition.Find() == nil
	if procedure && (wanted || glass) {
		data := struct {
			attribute uint32
			data      *accentPolicy
			size      uintptr
		}{19, &policy, unsafe.Sizeof(policy)}
		ok, _, _ := setComposition.Call(window, uintptr(unsafe.Pointer(&data)))
		if wanted && ok != 0 {
			margins := [4]int32{-1, -1, -1, -1}
			hr, _, _ := dwmExtend.Call(window, uintptr(unsafe.Pointer(&margins)))
			if int32(hr) >= 0 {
				return true
			}
		}
		if wanted {
			policy = accentPolicy{}
			setComposition.Call(window, uintptr(unsafe.Pointer(&data)))
		}
	}
	if glass {
		margins := [4]int32{}
		dwmExtend.Call(window, uintptr(unsafe.Pointer(&margins)))
	}
	return false
}

func frameValue(window uintptr, attribute uintptr, value uint32) bool {
	hr, _, _ := dwmAttribute.Call(window, attribute, uintptr(unsafe.Pointer(&value)), 4)
	return int32(hr) >= 0
}

func applyFrame(window uintptr, translucent bool) {
	// Windows 11 can supply the frame and round corners without a window region.
	frameValue(window, 33, 2)
	var darkMode uint32 = 1
	if look.Theme == light {
		darkMode = 0
	}
	frameValue(window, 20, darkMode)
	border := uint32(colors.border)
	if translucent {
		border = 0xffffffff // let the compositor select the glass border
	}
	frameValue(window, 34, border)
}

func roundFallback(window uintptr, width, height int32) {
	if frameValue(window, 33, 2) {
		return
	}
	radius := dpi(16)
	rgn := call(gdi32, "CreateRoundRectRgn", 0, 0, up(width+1), up(height+1), up(radius), up(radius))
	if rgn != 0 && call(user32, "SetWindowRgn", window, rgn, 1) == 0 {
		call(gdi32, "DeleteObject", rgn)
	}
}
