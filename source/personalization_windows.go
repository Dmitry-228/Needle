package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

const (
	personWidth, personHeight = 392, 260
	firstThemeID              = 200
	closePersonID             = 204
	transparencyID            = 205
	widthID                   = 206
	wmDrawItem                = 0x002B
	wmNotify                  = 0x004E
	wmHScroll                 = 0x0114
	wsTabStop                 = 0x00010000
	tbmGetPos                 = 0x0400
	tbmSetPos                 = 0x0405
	tbmSetRange               = 0x0406
	tbmSetPageSize            = 0x0415
	tbmSetLineSize            = 0x0417
	tbmThumbRect              = 0x0419
	tbmChannelRect            = 0x041A
)

var person struct {
	window, close, transparency, width, heading uintptr
	buttons                                     [len(themes)]uintptr
}

var (
	personClass = u16("NeedlePersonalization")
	personProc  uintptr
)

func openPersonalization() {
	if person.window != 0 {
		call(user32, "SetForegroundWindow", person.window)
		return
	}
	if personProc == 0 {
		controls := struct{ size, classes uint32 }{8, 4} // ICC_BAR_CLASSES
		if call(systemDLL("comctl32.dll"), "InitCommonControlsEx", uintptr(unsafe.Pointer(&controls))) == 0 {
			notify("Не удалось загрузить элементы персонализации.")
			return
		}
		proc := syscall.NewCallback(personalizationProc)
		class := winclass{size: uint32(unsafe.Sizeof(winclass{})), wndProc: proc, instance: instance,
			cursor: call(user32, "LoadCursorW", 0, 32512), className: personClass}
		if call(user32, "RegisterClassExW", uintptr(unsafe.Pointer(&class))) == 0 {
			notify("Не удалось открыть окно персонализации.")
			return
		}
		personProc = proc
	}
	if !visible {
		showWindow()
	}
	person.window = call(user32, "CreateWindowExW", wsExToolWindow|0x00010000, // WS_EX_CONTROLPARENT
		uintptr(unsafe.Pointer(personClass)), uintptr(unsafe.Pointer(u16("Персонализация"))),
		wsPopup|wsClipChildren, 0, 0, up(dpi(personWidth)), up(dpi(personHeight)), hwnd, 0, instance, 0)
	if person.window == 0 {
		notify("Не удалось открыть окно персонализации.")
		return
	}
	child := func(class, name string, style, id uintptr) uintptr {
		return call(user32, "CreateWindowExW", 0, uintptr(unsafe.Pointer(u16(class))), uintptr(unsafe.Pointer(u16(name))),
			wsChild|wsVisible|wsTabStop|style, 0, 0, 0, 0, person.window, id, instance, 0)
	}
	for i, t := range themes {
		person.buttons[i] = child("BUTTON", string(t), 0x000b, uintptr(firstThemeID+i)) // BS_OWNERDRAW
	}
	person.transparency = child("msctls_trackbar32", "Прозрачность Acrylic", 0x0010, transparencyID)
	person.width = child("msctls_trackbar32", "Ширина окна", 0x0010, widthID)
	person.close = child("BUTTON", "Закрыть", 0x000b, closePersonID)
	for _, control := range append(person.buttons[:], person.transparency, person.width, person.close) {
		if control == 0 {
			closePersonalization()
			notify("Не удалось создать элементы персонализации.")
			return
		}
	}
	setSlider(person.transparency, minTransparency, maxTransparency, look.Transparency, 1, 5)
	setSlider(person.width, minWidth, maxWidth, int(look.Width), 10, 40)
	applyFrame(person.window, false)
	layoutPersonalization()
	resize(true)
	personInvalidate()
	call(user32, "ShowWindow", person.window, 5)
	call(user32, "SetForegroundWindow", person.window)
	for i, t := range themes {
		if t == look.Theme {
			call(user32, "SetFocus", person.buttons[i])
		}
	}
}

func setSlider(window uintptr, low, high, value, step, page int) {
	call(user32, "SendMessageW", window, tbmSetRange, 1, uintptr(low|high<<16))
	call(user32, "SendMessageW", window, tbmSetLineSize, 0, uintptr(step))
	call(user32, "SendMessageW", window, tbmSetPageSize, 0, uintptr(page))
	call(user32, "SendMessageW", window, tbmSetPos, 1, uintptr(value))
}

func closePersonalization() {
	if person.window != 0 {
		flushAppearance()
		call(user32, "DestroyWindow", person.window)
		resize(true)
	}
}

func personInvalidate() {
	if person.window == 0 {
		return
	}
	enable := uintptr(0)
	if look.Theme == acrylic {
		enable = 1
	}
	if person.transparency != 0 && (call(user32, "IsWindowEnabled", person.transparency) != 0) != (enable != 0) {
		call(user32, "EnableWindow", person.transparency, enable)
	}
	call(user32, "RedrawWindow", person.window, 0, 0, 0x0081)
}

func layoutPersonalization() {
	if person.window == 0 {
		return
	}
	old := person.heading
	person.heading = uiFont(21, 600)
	if old != 0 {
		call(gdi32, "DeleteObject", old)
	}
	for i, button := range person.buttons {
		call(user32, "MoveWindow", button, up(dpi(22+int32(i)*89)), up(dpi(83)), up(dpi(81)), up(dpi(35)), 1)
	}
	call(user32, "MoveWindow", person.close, up(dpi(personWidth-53)), up(dpi(17)), up(dpi(32)), up(dpi(32)), 1)
	call(user32, "MoveWindow", person.transparency, up(dpi(20)), up(dpi(154)), up(dpi(personWidth-40)), up(dpi(26)), 1)
	call(user32, "MoveWindow", person.width, up(dpi(20)), up(dpi(218)), up(dpi(personWidth-40)), up(dpi(26)), 1)
	positionPersonalization()
}

func positionPersonalization() {
	if person.window == 0 {
		return
	}
	var anchor rect
	call(user32, "GetWindowRect", hwnd, uintptr(unsafe.Pointer(&anchor)))
	w, h, gap := dpi(personWidth), dpi(personHeight), dpi(12)
	work := launcherWork
	x, y := anchor.right+gap, anchor.top
	if x+w > work.right-gap {
		x = anchor.left - w - gap
	}
	if x < work.left+gap {
		x = min(max(work.left, anchor.right-w), max(work.left, work.right-w))
		y = anchor.top + dpi(resultsStart)
	}
	y = max(work.top, min(y, work.bottom-h))
	call(user32, "SetWindowPos", person.window, 0, up(x), up(y), up(w), up(h), 0x14)
	roundFallback(person.window, w, h)
}

func personalizationProc(window uintptr, msg uint32, w, l uintptr) uintptr {
	switch msg {
	case wmErase:
		return 1
	case wmPaint:
		paintSurface(window, false, paintPersonalization)
		return 0
	case wmCommand:
		id := int(w & 0xffff)
		switch {
		case id >= firstThemeID && id < firstThemeID+len(themes):
			next := look
			next.Theme = themes[id-firstThemeID]
			updateAppearance(next)
			return 0
		case id == closePersonID || id == 2: // IDCANCEL from Escape
			closePersonalization()
			return 0
		}
	case wmHScroll:
		next := look
		switch l {
		case person.transparency:
			if look.Theme != acrylic {
				break
			}
			next.Transparency = int(call(user32, "SendMessageW", l, tbmGetPos, 0, 0))
		case person.width:
			next.Width = int32(call(user32, "SendMessageW", l, tbmGetPos, 0, 0))
		}
		updateAppearance(next)
		return 0
	case wmDrawItem:
		if l != 0 {
			drawPreferenceButton((*preferenceButton)(unsafe.Pointer(l)))
			return 1
		}
	case wmNotify:
		if l != 0 {
			return drawSlider((*sliderDraw)(unsafe.Pointer(l)))
		}
	case wmClose:
		closePersonalization()
		return 0
	case wmDestroy:
		if person.heading != 0 {
			call(gdi32, "DeleteObject", person.heading)
		}
		person.window, person.heading, person.close, person.transparency, person.width = 0, 0, 0, 0, 0
		clear(person.buttons[:])
		return 0
	}
	return call(user32, "DefWindowProcW", window, uintptr(msg), w, l)
}

func paintPersonalization(dc uintptr, bounds rect) {
	fill(dc, bounds, colors.background)
	drawText(dc, "Персонализация", rect{dpi(22), dpi(15), bounds.right - dpi(60), dpi(51)}, person.heading, colors.primary, 0)
	drawText(dc, "Тема", rect{dpi(22), dpi(58), bounds.right - dpi(22), dpi(80)}, smallFont, colors.secondary, 0)
	opacityLabel := "Прозрачность Acrylic"
	if look.Theme == acrylic && !glass {
		opacityLabel += " · эффект недоступен"
	}
	drawText(dc, opacityLabel, rect{dpi(22), dpi(127), bounds.right - dpi(72), dpi(153)}, smallFont, colors.secondary, 0)
	drawText(dc, fmt.Sprintf("%d %%", look.Transparency), rect{dpi(22), dpi(127), bounds.right - dpi(22), dpi(153)}, smallFont, colors.highlight, 2)
	drawText(dc, "Ширина поискового окна", rect{dpi(22), dpi(191), bounds.right - dpi(90), dpi(217)}, smallFont, colors.secondary, 0)
	drawText(dc, fmt.Sprintf("%d пкс", look.Width), rect{dpi(22), dpi(191), bounds.right - dpi(22), dpi(217)}, smallFont, colors.highlight, 2)
	if appearanceSaveErr {
		drawText(dc, "Не удалось сохранить настройки", rect{dpi(22), bounds.bottom - dpi(20), bounds.right - dpi(22), bounds.bottom}, smallFont, colors.secondary, 0)
	}
}

type preferenceButton struct {
	controlType, id, item, action, state uint32
	window, dc                           uintptr
	bounds                               rect
	data                                 uintptr
}

func drawPreferenceButton(button *preferenceButton) {
	dc, r, id := button.dc, button.bounds, int(button.id)
	fill(dc, r, colors.background)
	if id == closePersonID {
		round(dc, r, colors.field, dpi(10))
		drawText(dc, "×", r, mainFont, colors.primary, 1)
	} else if id >= firstThemeID && id < firstThemeID+len(themes) {
		t := themes[id-firstThemeID]
		surface, border, ink := colors.field, colors.border, colors.primary
		if t == look.Theme || button.state&1 != 0 {
			surface, border, ink = colors.selected, colors.highlight, colors.highlight
		}
		round(dc, r, border, dpi(12))
		round(dc, rect{r.left + 1, r.top + 1, r.right - 1, r.bottom - 1}, surface, dpi(11))
		drawText(dc, string(t), r, smallFont, ink, 1)
	}
	if button.state&0x10 != 0 {
		focus := rect{r.left + dpi(4), r.top + dpi(4), r.right - dpi(4), r.bottom - dpi(4)}
		call(user32, "DrawFocusRect", dc, uintptr(unsafe.Pointer(&focus)))
	}
}

type sliderDraw struct {
	hdr struct {
		window, id uintptr
		code       int32
	}
	stage uint32
	dc    uintptr
	r     rect
}

func drawSlider(draw *sliderDraw) uintptr {
	window := draw.hdr.window
	if draw.hdr.code != -12 || draw.stage != 1 || (window != person.transparency && window != person.width) {
		return 0
	}
	var bounds, channel, thumb rect
	call(user32, "GetClientRect", window, uintptr(unsafe.Pointer(&bounds)))
	call(user32, "SendMessageW", window, tbmThumbRect, 0, uintptr(unsafe.Pointer(&thumb)))
	call(user32, "SendMessageW", window, tbmChannelRect, 0, uintptr(unsafe.Pointer(&channel)))
	fill(draw.dc, bounds, colors.background)
	y, x := (thumb.top+thumb.bottom)/2, (thumb.left+thumb.right)/2
	track := rect{channel.left, y - dpi(2), channel.right, y + dpi(2)}
	round(draw.dc, track, colors.border, dpi(4))
	ink := colors.highlight
	if call(user32, "IsWindowEnabled", window) != 0 {
		round(draw.dc, rect{track.left, track.top, x, track.bottom}, ink, dpi(4))
	} else {
		ink = colors.secondary
	}
	radius := dpi(7)
	round(draw.dc, rect{x - radius, y - radius, x + radius, y + radius}, ink, radius*2)
	if call(user32, "GetFocus") == window {
		focus := rect{x - dpi(10), y - dpi(10), x + dpi(10), y + dpi(10)}
		call(user32, "DrawFocusRect", draw.dc, uintptr(unsafe.Pointer(&focus)))
	}
	return 4 // CDRF_SKIPDEFAULT
}
