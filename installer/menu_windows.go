package main

import (
	"log"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// 托盘菜单：自绘卡片式弹出菜单（分层窗口 + 软件光栅化），
// 黑白极简风：白色小卡片、8px 圆角、浅灰细边框与阴影、左侧小图标 + 文字行。
// 选中行铺浅灰高亮，KeepOpen 的项点击后原位重弹。

// trayMenuIcon 菜单项左侧的图标。
type trayMenuIcon int

const (
	trayIconPlay trayMenuIcon = iota
	trayIconDownload
	trayIconClock
	trayIconCheck
	trayIconRestart
	trayIconPower
)

// trayMenuEntry 描述菜单的一项；Separator 为 true 时画一条分隔线。
// Toggle 的项（开机启动）左侧图标按 Checked 显示绿色 / 红色对勾，不再在右侧另画勾选标记。
type trayMenuEntry struct {
	Label     string
	Icon      trayMenuIcon
	Separator bool
	KeepOpen  bool
	Checked   bool
	Toggle    bool
	Danger    bool
	Action    func()
}

type winPoint struct {
	X int32
	Y int32
}

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

const (
	wmTimer         = 0x0113
	wmMouseMove     = 0x0200
	wmLButtonDown   = 0x0201
	wmLButtonUp     = 0x0202
	wmRButtonDown   = 0x0204
	wmMouseLeave    = 0x02A3
	wmKeyDown       = 0x0100
	wmSetCursor     = 0x0020
	wmActivate      = 0x0006
	wmMouseActivate = 0x0021
	wmEraseBkgnd    = 0x0014

	trayMenuTimerID = 1

	swHide     = 0
	swShow     = 5
	maActivate = 1
	tmeLeave   = 0x0002

	vkEscape = 0x1B
	vkReturn = 0x0D
	vkSpace  = 0x20
	vkDown   = 0x28
	vkUp     = 0x26

	monitorDefaultToNearest = 0x02

	idcArrow       = 32512
	wsPopup        = 0x80000000
	wsExLayered    = 0x00080000
	wsExToolWindow = 0x00000080
	wsExTopmost    = 0x00000008

	ulwAlpha   = 0x02
	acSrcAlpha = 0x01

	// 布局常量（逻辑像素，按 DPI 缩放）
	// 紧凑黑白卡片：左侧小图标 + 文字、细分割线，宽度尽量收窄。
	menuMargin      = 14.0
	menuCardPadX    = 5.0
	menuCardPadY    = 5.0
	menuRowH        = 34.0
	menuSepH        = 7.0
	menuRowPadLeft  = 10.0
	menuIconSize    = 15.0
	menuIconGap     = 8.0
	menuRowPadRight = 10.0
	menuMinCardW    = 148.0
	menuCardRadius  = 8.0
	menuRowRadius   = 6.0
	menuFontSize    = 14.0
	menuFontWeight  = 400
)

var (
	menuKernel32 = syscall.NewLazyDLL("kernel32.dll")
	menuUser32   = syscall.NewLazyDLL("user32.dll")
	menuGdi32    = syscall.NewLazyDLL("gdi32.dll")
	menuShcore   = syscall.NewLazyDLL("shcore.dll")

	pGetModuleHandleW    = menuKernel32.NewProc("GetModuleHandleW")
	pRegisterClassExW    = menuUser32.NewProc("RegisterClassExW")
	pCreateWindowExW     = menuUser32.NewProc("CreateWindowExW")
	pDefWindowProcW      = menuUser32.NewProc("DefWindowProcW")
	pDestroyWindow       = menuUser32.NewProc("DestroyWindow")
	pShowWindow          = menuUser32.NewProc("ShowWindow")
	pSetFocus            = menuUser32.NewProc("SetFocus")
	pTrackMouseEvent     = menuUser32.NewProc("TrackMouseEvent")
	pGetCursorPosM       = menuUser32.NewProc("GetCursorPos")
	pGetSystemMetricsM   = menuUser32.NewProc("GetSystemMetrics")
	pMonitorFromPoint    = menuUser32.NewProc("MonitorFromPoint")
	pGetMonitorInfoW     = menuUser32.NewProc("GetMonitorInfoW")
	pSetTimer            = menuUser32.NewProc("SetTimer")
	pKillTimer           = menuUser32.NewProc("KillTimer")
	pPostMessageW        = menuUser32.NewProc("PostMessageW")
	pSetForegroundWindow = menuUser32.NewProc("SetForegroundWindow")
	pGetMessageW         = menuUser32.NewProc("GetMessageW")
	pTranslateMessage    = menuUser32.NewProc("TranslateMessage")
	pDispatchMessageW    = menuUser32.NewProc("DispatchMessageW")
	pUpdateLayeredWindow = menuUser32.NewProc("UpdateLayeredWindow")
	pGetDpiForMonitor    = menuShcore.NewProc("GetDpiForMonitor")
	pDrawTextW           = menuUser32.NewProc("DrawTextW")
	pGetDC               = menuUser32.NewProc("GetDC")
	pReleaseDC           = menuUser32.NewProc("ReleaseDC")
	pLoadCursorW         = menuUser32.NewProc("LoadCursorW")
	pSetCursor           = menuUser32.NewProc("SetCursor")

	pCreateCompatibleDC    = menuGdi32.NewProc("CreateCompatibleDC")
	pCreateDIBSection      = menuGdi32.NewProc("CreateDIBSection")
	pSelectObject          = menuGdi32.NewProc("SelectObject")
	pDeleteObject          = menuGdi32.NewProc("DeleteObject")
	pDeleteDC              = menuGdi32.NewProc("DeleteDC")
	pCreateFontW           = menuGdi32.NewProc("CreateFontW")
	pGetTextExtentPoint32W = menuGdi32.NewProc("GetTextExtentPoint32W")
	pSetTextColor          = menuGdi32.NewProc("SetTextColor")
	pSetBkMode             = menuGdi32.NewProc("SetBkMode")
	pGetDeviceCaps         = menuGdi32.NewProc("GetDeviceCaps")

	trayMenuClassName, _ = syscall.UTF16PtrFromString("ManyMouthTrayMenuPopup")
	trayMenuWndProc      = syscall.NewCallback(trayMenuWindowProc)
	trayMenuClassOnce    sync.Once
	trayMenuShowMu       sync.Mutex

	// trayMenuShowing 表示当前有菜单正在弹出；trayMenuLastClose 记录最近一次菜单关闭的时间（UnixNano，0 表示还没弹过）。
	trayMenuShowing   atomic.Bool
	trayMenuLastClose atomic.Int64

	activePopup *trayMenuPopup

	// menuArrowCursor 是菜单窗口使用的标准箭头光标；窗口类不设光标时
	// 系统会沿用启动时的忙等光标（漏斗），所以要显式设成箭头。
	menuArrowCursor uintptr
)

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

func ensureTrayMenuClass() {
	trayMenuClassOnce.Do(func() {
		hInst, _, _ := pGetModuleHandleW.Call(0)
		cur, _, _ := pLoadCursorW.Call(0, idcArrow)
		menuArrowCursor = cur
		wc := wndClassEx{
			cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
			lpfnWndProc:   trayMenuWndProc,
			hInstance:     hInst,
			hCursor:       cur,
			lpszClassName: trayMenuClassName,
		}
		pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	})
}

func monitorWorkArea(pt winPoint) winRect {
	packed := uintptr(uint32(pt.X)) | uintptr(uint32(pt.Y))<<32
	hmon, _, _ := pMonitorFromPoint.Call(packed, monitorDefaultToNearest)
	type monitorInfo struct {
		CbSize    uint32
		RcMonitor winRect
		RcWork    winRect
		DwFlags   uint32
	}
	if hmon != 0 {
		mi := monitorInfo{CbSize: uint32(unsafe.Sizeof(monitorInfo{}))}
		pGetMonitorInfoW.Call(hmon, uintptr(unsafe.Pointer(&mi)))
		return mi.RcWork
	}
	sw, _, _ := pGetSystemMetricsM.Call(0)
	sh, _, _ := pGetSystemMetricsM.Call(1)
	return winRect{Left: 0, Top: 0, Right: int32(sw), Bottom: int32(sh)}
}

// menuScaleForPoint 取光标所在显示器的 DPI 缩放（96 为 1.0）。
func menuScaleForPoint(pt winPoint) float64 {
	packed := uintptr(uint32(pt.X)) | uintptr(uint32(pt.Y))<<32
	hmon, _, _ := pMonitorFromPoint.Call(packed, monitorDefaultToNearest)
	if hmon != 0 && pGetDpiForMonitor.Find() == nil {
		var dx, dy uint32
		r, _, _ := pGetDpiForMonitor.Call(hmon, 0, uintptr(unsafe.Pointer(&dx)), uintptr(unsafe.Pointer(&dy)))
		if r == 0 && dx >= 96 {
			return float64(dx) / 96.0
		}
	}
	if dc, _, _ := pGetDC.Call(0); dc != 0 {
		dpi, _, _ := pGetDeviceCaps.Call(dc, 88)
		pReleaseDC.Call(0, dc)
		if dpi >= 96 {
			return float64(dpi) / 96.0
		}
	}
	return 1
}

// trayMenuIsShowing 返回当前是否正有托盘菜单在弹出。
func trayMenuIsShowing() bool {
	return trayMenuShowing.Load()
}

// trayMenuClosedBefore 返回最近一次菜单关闭是否早于 t。
// 若菜单是在 t 之后（含同一时刻）才关闭的，说明 t 这次点击只是把已经打开的菜单关掉，不应再弹回来。
func trayMenuClosedBefore(t time.Time) bool {
	last := trayMenuLastClose.Load()
	return last == 0 || last < t.UnixNano()
}

// ---------- 颜色与基础几何 ----------

type menuRGB struct{ R, G, B float32 }

func rgb255(r, g, b uint8) menuRGB {
	return menuRGB{float32(r) / 255, float32(g) / 255, float32(b) / 255}
}

var (
	menuColorCard     = menuRGB{1, 1, 1}
	menuColorBorder   = rgb255(228, 228, 228)
	menuColorInk      = rgb255(17, 17, 17)
	menuColorMuted    = rgb255(150, 150, 150)
	menuColorAccent   = rgb255(17, 17, 17)
	menuColorDanger   = rgb255(17, 17, 17)
	menuColorShadow   = rgb255(0, 0, 0)
	menuColorCheckOn  = rgb255(34, 197, 94)
	menuColorCheckOff = rgb255(220, 38, 38)
)

type menuRectF struct{ X, Y, W, H float32 }

func (r menuRectF) right() float32  { return r.X + r.W }
func (r menuRectF) bottom() float32 { return r.Y + r.H }

// sdRoundRect 圆角矩形的有符号距离（像素空间，内部为负）。
func sdRoundRect(px, py, x, y, w, h, r float32) float32 {
	if r > w/2 {
		r = w / 2
	}
	if r > h/2 {
		r = h / 2
	}
	if r < 0 {
		r = 0
	}
	cx := x + w/2
	cy := y + h/2
	qx := max(px-cx, cx-px) - (w/2 - r)
	qy := max(py-cy, cy-py) - (h/2 - r)
	mx := max(qx, 0)
	my := max(qy, 0)
	return float32(math.Hypot(float64(mx), float64(my))) + min(max(qx, qy), 0) - r
}

// ---------- 像素表面与文字蒙版 ----------

// 像素格式：小端 BGRA（低位到高位 B,G,R,A），预乘 alpha，供 UpdateLayeredWindow 使用。

type menuSurface struct {
	w, h int
	dc   uintptr
	hbmp uintptr
	old  uintptr
	px   []uint32
}

type menuMask struct {
	w, h int
	dc   uintptr
	hbmp uintptr
	old  uintptr
	px   []uint32
}

type menuBitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type menuBitmapInfo struct {
	Header menuBitmapInfoHeader
	Colors uint32
}

func createMenuDIB(w, h int) (uintptr, unsafe.Pointer) {
	if w <= 0 || h <= 0 {
		return 0, nil
	}
	var bi menuBitmapInfo
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	bi.Header.Width = int32(w)
	bi.Header.Height = -int32(h)
	bi.Header.Planes = 1
	bi.Header.BitCount = 32
	bi.Header.Compression = 0 // BI_RGB
	var bits unsafe.Pointer
	hbmp, _, _ := pCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hbmp == 0 || bits == nil {
		return 0, nil
	}
	return hbmp, bits
}

func newMenuSurface(w, h int) *menuSurface {
	dc, _, _ := pCreateCompatibleDC.Call(0)
	if dc == 0 {
		return nil
	}
	hbmp, bits := createMenuDIB(w, h)
	if hbmp == 0 {
		pDeleteDC.Call(dc)
		return nil
	}
	old, _, _ := pSelectObject.Call(dc, hbmp)
	return &menuSurface{w: w, h: h, dc: dc, hbmp: hbmp, old: old, px: unsafe.Slice((*uint32)(bits), w*h)}
}

func (s *menuSurface) dispose() {
	if s == nil {
		return
	}
	if s.dc != 0 {
		pSelectObject.Call(s.dc, s.old)
		pDeleteDC.Call(s.dc)
		s.dc = 0
	}
	if s.hbmp != 0 {
		pDeleteObject.Call(s.hbmp)
		s.hbmp = 0
	}
}

func newMenuMask(w, h int) *menuMask {
	dc, _, _ := pCreateCompatibleDC.Call(0)
	if dc == 0 {
		return nil
	}
	hbmp, bits := createMenuDIB(w, h)
	if hbmp == 0 {
		pDeleteDC.Call(dc)
		return nil
	}
	old, _, _ := pSelectObject.Call(dc, hbmp)
	return &menuMask{w: w, h: h, dc: dc, hbmp: hbmp, old: old, px: unsafe.Slice((*uint32)(bits), w*h)}
}

func (m *menuMask) dispose() {
	if m == nil {
		return
	}
	if m.dc != 0 {
		pSelectObject.Call(m.dc, m.old)
		pDeleteDC.Call(m.dc)
		m.dc = 0
	}
	if m.hbmp != 0 {
		pDeleteObject.Call(m.hbmp)
		m.hbmp = 0
	}
}

// clear 把蒙版刷成白色（无文字）。
func (m *menuMask) clear() {
	for i := range m.px {
		m.px[i] = 0xFFFFFFFF
	}
}

// ---------- 字体与文字 ----------

type menuFonts struct {
	dc     uintptr
	hbmp   uintptr
	oldBmp uintptr
	font   uintptr
	oldFnt uintptr
}

func createMenuFont(scale float64) uintptr {
	height := int32(-math.Round(menuFontSize * scale))
	names := []string{"Microsoft YaHei UI", "Microsoft YaHei", "Segoe UI"}
	for _, name := range names {
		ptr, err := syscall.UTF16PtrFromString(name)
		if err != nil {
			continue
		}
		h, _, _ := pCreateFontW.Call(
			uintptr(int64(height)), 0, 0, 0,
			menuFontWeight,
			0, 0, 0,
			1, // DEFAULT_CHARSET
			0, 0,
			4, // ANTIALIASED_QUALITY
			0,
			uintptr(unsafe.Pointer(ptr)),
		)
		if h != 0 {
			return h
		}
	}
	return 0
}

func newMenuFonts(scale float64) *menuFonts {
	dc, _, _ := pCreateCompatibleDC.Call(0)
	if dc == 0 {
		return nil
	}
	hbmp, _ := createMenuDIB(8, 8)
	if hbmp == 0 {
		pDeleteDC.Call(dc)
		return nil
	}
	oldBmp, _, _ := pSelectObject.Call(dc, hbmp)
	font := createMenuFont(scale)
	var oldFnt uintptr
	if font != 0 {
		oldFnt, _, _ = pSelectObject.Call(dc, font)
	}
	return &menuFonts{dc: dc, hbmp: hbmp, oldBmp: oldBmp, font: font, oldFnt: oldFnt}
}

func (f *menuFonts) width(text string) float32 {
	if f == nil || f.font == 0 || text == "" {
		return 0
	}
	u, err := syscall.UTF16FromString(text)
	if err != nil || len(u) < 2 {
		return 0
	}
	var size struct{ cx, cy int32 }
	pGetTextExtentPoint32W.Call(f.dc, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)-1), uintptr(unsafe.Pointer(&size)))
	return float32(size.cx)
}

func (f *menuFonts) dispose() {
	if f == nil {
		return
	}
	if f.dc != 0 {
		if f.oldFnt != 0 {
			pSelectObject.Call(f.dc, f.oldFnt)
		}
		if f.oldBmp != 0 {
			pSelectObject.Call(f.dc, f.oldBmp)
		}
		pDeleteDC.Call(f.dc)
		f.dc = 0
	}
	if f.font != 0 {
		pDeleteObject.Call(f.font)
		f.font = 0
	}
	if f.hbmp != 0 {
		pDeleteObject.Call(f.hbmp)
		f.hbmp = 0
	}
}

// ---------- 图标几何：见 icons_lucide.go（直接使用站点 lucide 图标数据） ----------

type iconPt struct{ X, Y float32 }

// iconSpec 是一枚图标展开后的折线集合（24x24 网格），由 drawIcon 按 2 单位圆头描边光栅化。
type iconSpec struct {
	lines [][]iconPt
}

func distSegment(px, py float32, a, b iconPt) float32 {
	dx := b.X - a.X
	dy := b.Y - a.Y
	if dx == 0 && dy == 0 {
		return float32(math.Hypot(float64(px-a.X), float64(py-a.Y)))
	}
	t := ((px-a.X)*dx + (py-a.Y)*dy) / (dx*dx + dy*dy)
	t = min(max(t, 0), 1)
	qx := a.X + t*dx
	qy := a.Y + t*dy
	return float32(math.Hypot(float64(px-qx), float64(py-qy)))
}

func iconDistance(spec iconSpec, x, y float32) float32 {
	best := float32(math.MaxFloat32)
	for _, poly := range spec.lines {
		for i := 0; i+1 < len(poly); i++ {
			if d := distSegment(x, y, poly[i], poly[i+1]); d < best {
				best = d
			}
		}
	}
	return best
}

// ---------- 像素混合 ----------

func clampByte(v float32) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return uint8(v*255 + 0.5)
}

func packMenuPixel(a, r, g, b float32) uint32 {
	return uint32(clampByte(b)) | uint32(clampByte(g))<<8 | uint32(clampByte(r))<<16 | uint32(clampByte(a))<<24
}

// blendPixelAt 以直通色 color + 透明度 a 做 source-over 混合（目标为预乘像素）。
func blendPixelAt(surf *menuSurface, x, y int, color menuRGB, a float32) {
	if x < 0 || y < 0 || x >= surf.w || y >= surf.h || a <= 0 {
		return
	}
	if a > 1 {
		a = 1
	}
	i := y*surf.w + x
	dst := surf.px[i]
	inv := 1 - a
	sr, sg, sb := color.R*a, color.G*a, color.B*a
	dr := float32((dst>>16)&0xff) / 255
	dg := float32((dst>>8)&0xff) / 255
	db := float32(dst&0xff) / 255
	da := float32(dst>>24) / 255
	surf.px[i] = packMenuPixel(a+da*inv, sr+dr*inv, sg+dg*inv, sb+db*inv)
}

func fillRoundRect(surf *menuSurface, r menuRectF, radius float32, color menuRGB, alpha float32) {
	if r.W <= 0 || r.H <= 0 || alpha <= 0 {
		return
	}
	x0 := max(0, int(math.Floor(float64(r.X)))-1)
	y0 := max(0, int(math.Floor(float64(r.Y)))-1)
	x1 := min(surf.w, int(math.Ceil(float64(r.right())))+1)
	y1 := min(surf.h, int(math.Ceil(float64(r.bottom())))+1)
	for y := y0; y < y1; y++ {
		py := float32(y) + 0.5
		for x := x0; x < x1; x++ {
			px := float32(x) + 0.5
			d := sdRoundRect(px, py, r.X, r.Y, r.W, r.H, radius)
			if cov := min(max(0.5-d, 0), 1); cov > 0 {
				blendPixelAt(surf, x, y, color, cov*alpha)
			}
		}
	}
}

func drawIcon(surf *menuSurface, spec iconSpec, rect menuRectF, color menuRGB, alpha float32) {
	if rect.W <= 0 || rect.H <= 0 {
		return
	}
	unit := rect.W / 24
	halfPx := unit // 2 单位描边的半宽
	pad := halfPx + 1
	x0 := max(0, int(math.Floor(float64(rect.X-pad))))
	y0 := max(0, int(math.Floor(float64(rect.Y-pad))))
	x1 := min(surf.w, int(math.Ceil(float64(rect.right()+pad))))
	y1 := min(surf.h, int(math.Ceil(float64(rect.bottom()+pad))))
	for y := y0; y < y1; y++ {
		py := float32(y) + 0.5
		for x := x0; x < x1; x++ {
			px := float32(x) + 0.5
			ix := (px - rect.X) / unit
			iy := (py - rect.Y) / unit
			d := iconDistance(spec, ix, iy) * unit
			if cov := min(max(halfPx+0.5-d, 0), 1); cov > 0 {
				blendPixelAt(surf, x, y, color, cov*alpha)
			}
		}
	}
}

func drawMaskText(mask *menuMask, text string, rect menuRectF) {
	if mask == nil || text == "" {
		return
	}
	u, err := syscall.UTF16FromString(text)
	if err != nil || len(u) < 2 {
		return
	}
	r := winRect{
		Left:   int32(math.Floor(float64(rect.X))),
		Top:    int32(math.Floor(float64(rect.Y))),
		Right:  int32(math.Ceil(float64(rect.right()))),
		Bottom: int32(math.Ceil(float64(rect.bottom()))),
	}
	// DT_LEFT | DT_VCENTER | DT_SINGLELINE | DT_NOPREFIX
	pDrawTextW.Call(mask.dc, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)-1), uintptr(unsafe.Pointer(&r)), 0x0824)
}

func compositeMaskText(surf *menuSurface, mask *menuMask, area menuRectF, color menuRGB, alpha float32) {
	if surf == nil || mask == nil || surf.w != mask.w || surf.h != mask.h {
		return
	}
	x0 := max(0, int(math.Floor(float64(area.X))))
	y0 := max(0, int(math.Floor(float64(area.Y))))
	x1 := min(surf.w, int(math.Ceil(float64(area.right()))))
	y1 := min(surf.h, int(math.Ceil(float64(area.bottom()))))
	for y := y0; y < y1; y++ {
		rowOff := y * surf.w
		for x := x0; x < x1; x++ {
			v := mask.px[rowOff+x]
			r := float32((v>>16)&0xff) / 255
			if r >= 0.999 {
				continue
			}
			blendPixelAt(surf, x, y, color, (1-r)*alpha)
		}
	}
}

// ---------- 布局 ----------

type menuRowLayout struct {
	idx        int
	separator  bool
	selectable bool
	row        menuRectF
	iconRect   menuRectF
	label      menuRectF
	labelText  string
	labelColor menuRGB
	icon       trayMenuIcon
	iconColor  menuRGB
}

type menuLayout struct {
	s          float32
	winW, winH int
	margin     float32
	card       menuRectF
	cardRadius float32
	rowRadius  float32
	rows       []menuRowLayout
}

func buildMenuLayout(entries []trayMenuEntry, scale float64, measure func(string) float32) *menuLayout {
	s := float32(scale)
	lx := func(v float64) float32 { return float32(v) * s }
	margin := lx(menuMargin)
	cardPadX := lx(menuCardPadX)
	cardPadY := lx(menuCardPadY)
	rowH := lx(menuRowH)
	sepH := lx(menuSepH)
	rowPadLeft := lx(menuRowPadLeft)
	iconSize := lx(menuIconSize)
	iconGap := lx(menuIconGap)
	rowPadRight := lx(menuRowPadRight)

	maxRowW := float32(0)
	for _, e := range entries {
		if e.Separator {
			continue
		}
		w := rowPadLeft + iconSize + iconGap + measure(e.Label) + rowPadRight
		if w > maxRowW {
			maxRowW = w
		}
	}
	cardW := max(maxRowW+2*cardPadX, lx(menuMinCardW))
	cardH := float32(2 * cardPadY)
	for _, e := range entries {
		if e.Separator {
			cardH += sepH
		} else {
			cardH += rowH
		}
	}
	cardW = float32(math.Ceil(float64(cardW)))
	cardH = float32(math.Ceil(float64(cardH)))

	lay := &menuLayout{
		s:          s,
		margin:     margin,
		card:       menuRectF{margin, margin, cardW, cardH},
		cardRadius: lx(menuCardRadius),
		rowRadius:  lx(menuRowRadius),
		winW:       int(math.Ceil(float64(cardW + 2*margin))),
		winH:       int(math.Ceil(float64(cardH + 2*margin))),
	}

	y := margin + cardPadY
	for i, e := range entries {
		if e.Separator {
			lay.rows = append(lay.rows, menuRowLayout{
				idx:       i,
				separator: true,
				row:       menuRectF{margin + cardPadX, y, cardW - 2*cardPadX, sepH},
			})
			y += sepH
			continue
		}
		row := menuRectF{margin + cardPadX, y, cardW - 2*cardPadX, rowH}
		iconRect := menuRectF{row.X + rowPadLeft, y + (rowH-iconSize)/2, iconSize, iconSize}

		labelX := iconRect.right() + iconGap
		labelW := row.right() - labelX - rowPadRight + 2*s
		item := menuRowLayout{
			idx:        i,
			selectable: e.Action != nil,
			row:        row,
			iconRect:   iconRect,
			label:      menuRectF{labelX, y, max(labelW, 0), rowH},
			labelText:  e.Label,
			icon:       e.Icon,
		}
		switch {
		case e.Toggle:
			// 开关项：左侧对勾表示状态，开启绿色、关闭红色。
			item.icon = trayIconCheck
			item.labelColor = menuColorInk
			if e.Checked {
				item.iconColor = menuColorCheckOn
			} else {
				item.iconColor = menuColorCheckOff
			}
		case e.Action == nil:
			item.labelColor = menuColorMuted
			item.iconColor = menuColorMuted
		case e.Danger:
			item.labelColor = menuColorInk
			item.iconColor = menuColorDanger
		default:
			item.labelColor = menuColorInk
			item.iconColor = menuColorAccent
		}
		lay.rows = append(lay.rows, item)
		y += rowH
	}
	return lay
}

// ---------- 绘制 ----------

func drawMenuShadow(surf *menuSurface, lay *menuLayout) {
	s := lay.s
	// 阴影半径控制在窗口留白（menuMargin）内，避免被窗口边缘硬切；整体很淡。
	pad := 12 * s
	offY := 2 * s
	const maxA float32 = 0.09
	x0 := max(0, int(math.Floor(float64(lay.card.X-pad))))
	y0 := max(0, int(math.Floor(float64(lay.card.Y-pad+offY))))
	x1 := min(surf.w, int(math.Ceil(float64(lay.card.right()+pad))))
	y1 := min(surf.h, int(math.Ceil(float64(lay.card.bottom()+pad+offY))))
	for y := y0; y < y1; y++ {
		py := float32(y) + 0.5
		for x := x0; x < x1; x++ {
			px := float32(x) + 0.5
			d := sdRoundRect(px, py-offY, lay.card.X, lay.card.Y, lay.card.W, lay.card.H, lay.cardRadius)
			if d > pad {
				continue
			}
			a := maxA
			if d > 0 {
				t := d / pad
				a = maxA * float32(math.Exp(-4.0*float64(t*t)))
			}
			blendPixelAt(surf, x, y, menuColorShadow, a)
		}
	}
}

func renderMenuFrame(surf *menuSurface, mask *menuMask, fonts *menuFonts, lay *menuLayout, hover, pressed int) {
	clear(surf.px)
	if mask != nil {
		mask.clear()
		if fonts != nil && fonts.font != 0 {
			pSelectObject.Call(mask.dc, fonts.font)
			pSetBkMode.Call(mask.dc, 1) // TRANSPARENT
			pSetTextColor.Call(mask.dc, 0)
		}
	}
	s := lay.s

	drawMenuShadow(surf, lay)

	// 卡片：先画边框色，再内缩画白底
	fillRoundRect(surf, lay.card, lay.cardRadius, menuColorBorder, 1)
	innerPad := max(s, 1)
	inner := menuRectF{lay.card.X + innerPad, lay.card.Y + innerPad, lay.card.W - 2*innerPad, lay.card.H - 2*innerPad}
	fillRoundRect(surf, inner, max(lay.cardRadius-innerPad, 0), menuColorCard, 1)

	for _, row := range lay.rows {
		if row.separator {
			cy := row.row.Y + row.row.H/2
			fillRoundRect(surf, menuRectF{row.row.X + 4*s, cy - 0.5*s, row.row.W - 8*s, max(s, 1)}, 0, menuColorBorder, 1)
			continue
		}
		if row.idx == pressed && row.selectable {
			fillRoundRect(surf, row.row, lay.rowRadius, menuColorAccent, 0.15)
		} else if row.idx == hover && row.selectable {
			fillRoundRect(surf, row.row, lay.rowRadius, menuColorAccent, 0.09)
		}
		drawIcon(surf, iconSpecFor(row.icon), row.iconRect, row.iconColor, 1)
		if mask != nil && row.labelText != "" {
			drawMaskText(mask, row.labelText, row.label)
		}
	}

	if mask != nil {
		for _, row := range lay.rows {
			if row.separator || row.labelText == "" {
				continue
			}
			compositeMaskText(surf, mask, row.label, row.labelColor, 1)
		}
	}
}

// ---------- 弹出窗口 ----------

type blendFunction struct {
	BlendOp             byte
	BlendFlags          byte
	SourceConstantAlpha byte
	AlphaFormat         byte
}

type menuWindowSize struct {
	W int32
	H int32
}

func updateLayeredPopup(hwnd uintptr, surf *menuSurface, x, y int) {
	if hwnd == 0 || surf == nil {
		return
	}
	ptDst := winPoint{int32(x), int32(y)}
	ptSrc := winPoint{0, 0}
	size := menuWindowSize{int32(surf.w), int32(surf.h)}
	blend := blendFunction{BlendOp: 0, BlendFlags: 0, SourceConstantAlpha: 255, AlphaFormat: acSrcAlpha}
	pUpdateLayeredWindow.Call(
		hwnd,
		0,
		uintptr(unsafe.Pointer(&ptDst)),
		uintptr(unsafe.Pointer(&size)),
		surf.dc,
		uintptr(unsafe.Pointer(&ptSrc)),
		0,
		uintptr(unsafe.Pointer(&blend)),
		ulwAlpha,
	)
}

type trayMenuPopup struct {
	hwnd    uintptr
	scale   float64
	anchor  winPoint
	work    winRect
	refresh func() []trayMenuEntry
	entries []trayMenuEntry
	fonts   *menuFonts
	surf    *menuSurface
	mask    *menuMask
	lay     *menuLayout
	hover   int
	pressed int
	done    bool
	result  int
}

// trackMouseEvent 给 TrackMouseEvent 用：请求鼠标离开窗口时发 WM_MOUSELEAVE。
type trackMouseEvent struct {
	CbSize      uint32
	DwFlags     uint32
	HWndTrack   uintptr
	DwHoverTime uint32
}

func (p *trayMenuPopup) prepareBuffers(w, h int) bool {
	if p.surf != nil && p.mask != nil && p.surf.w == w && p.surf.h == h {
		return true
	}
	p.surf.dispose()
	p.mask.dispose()
	surf := newMenuSurface(w, h)
	mask := newMenuMask(w, h)
	if surf == nil || mask == nil {
		surf.dispose()
		mask.dispose()
		p.surf, p.mask = nil, nil
		return false
	}
	p.surf, p.mask = surf, mask
	return true
}

func (p *trayMenuPopup) windowPos(lay *menuLayout) (int, int) {
	s := float32(p.scale)
	cardW := lay.card.W
	cardH := lay.card.H
	x := float32(p.anchor.X) - cardW + 4*s
	var y float32
	if p.anchor.Y >= (p.work.Top+p.work.Bottom)/2 {
		y = float32(p.anchor.Y) - cardH - 6*s
	} else {
		y = float32(p.anchor.Y) + 6*s
	}
	minX := float32(p.work.Left) + 4*s
	maxX := float32(p.work.Right) - cardW - 4*s
	x = min(max(x, minX), maxX)
	minY := float32(p.work.Top) + 4*s
	maxY := float32(p.work.Bottom) - cardH - 4*s
	y = min(max(y, minY), maxY)
	return int(math.Round(float64(x - lay.margin))), int(math.Round(float64(y - lay.margin)))
}

func (p *trayMenuPopup) render() bool {
	if p.fonts == nil {
		return false
	}
	lay := buildMenuLayout(p.entries, p.scale, p.fonts.width)
	if !p.prepareBuffers(lay.winW, lay.winH) {
		return false
	}
	p.lay = lay
	renderMenuFrame(p.surf, p.mask, p.fonts, lay, p.hover, p.pressed)
	x, y := p.windowPos(lay)
	updateLayeredPopup(p.hwnd, p.surf, x, y)
	return true
}

func (p *trayMenuPopup) redraw() {
	if p.surf == nil || p.lay == nil || p.fonts == nil {
		return
	}
	renderMenuFrame(p.surf, p.mask, p.fonts, p.lay, p.hover, p.pressed)
	x, y := p.windowPos(p.lay)
	updateLayeredPopup(p.hwnd, p.surf, x, y)
}

func (p *trayMenuPopup) rowAt(x, y int) int {
	if p.lay == nil {
		return -1
	}
	fx, fy := float32(x)+0.5, float32(y)+0.5
	for _, r := range p.lay.rows {
		if r.separator {
			continue
		}
		if fx >= r.row.X && fx < r.row.right() && fy >= r.row.Y && fy < r.row.bottom() {
			if !r.selectable {
				return -1
			}
			return r.idx
		}
	}
	return -1
}

func (p *trayMenuPopup) contains(x, y int) bool {
	if p.lay == nil {
		return false
	}
	return x >= 0 && y >= 0 && x < p.lay.winW && y < p.lay.winH
}

func (p *trayMenuPopup) setHover(h int) {
	if p.hover == h {
		return
	}
	p.hover = h
	p.redraw()
}

func (p *trayMenuPopup) moveSelection(dir int) {
	n := len(p.entries)
	if n == 0 {
		return
	}
	idx := p.hover
	for i := 0; i < n; i++ {
		idx += dir
		if idx < 0 {
			idx = n - 1
		}
		if idx >= n {
			idx = 0
		}
		if p.entries[idx].Action != nil {
			p.setHover(idx)
			return
		}
	}
}

func (p *trayMenuPopup) finish(result int) {
	if p.done {
		return
	}
	p.done = true
	p.result = result
	if p.hwnd != 0 {
		pKillTimer.Call(p.hwnd, trayMenuTimerID)
		pShowWindow.Call(p.hwnd, swHide)
	}
}

func (p *trayMenuPopup) onTimer() {
	if p.done || p.refresh == nil || p.fonts == nil {
		return
	}
	next := p.refresh()
	if trayMenuEntriesEqual(p.entries, next) {
		return
	}
	p.entries = next
	p.hover = -1
	p.pressed = -1
	p.render()
}

func (p *trayMenuPopup) onKey(vk uint32) {
	switch vk {
	case vkEscape:
		p.finish(-1)
	case vkReturn, vkSpace:
		if p.hover >= 0 && p.hover < len(p.entries) && p.entries[p.hover].Action != nil {
			p.finish(p.hover)
		}
	case vkDown:
		p.moveSelection(1)
	case vkUp:
		p.moveSelection(-1)
	}
}

func (p *trayMenuPopup) cleanup() {
	p.done = true
	if p.hwnd != 0 {
		pKillTimer.Call(p.hwnd, trayMenuTimerID)
	}
	p.surf.dispose()
	p.surf = nil
	p.mask.dispose()
	p.mask = nil
	p.fonts.dispose()
	p.fonts = nil
	if p.hwnd != 0 {
		pDestroyWindow.Call(p.hwnd)
		p.hwnd = 0
	}
}

func trayMenuEntriesEqual(a, b []trayMenuEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Label != b[i].Label || a[i].Icon != b[i].Icon || a[i].Separator != b[i].Separator ||
			a[i].KeepOpen != b[i].KeepOpen || a[i].Checked != b[i].Checked || a[i].Toggle != b[i].Toggle ||
			a[i].Danger != b[i].Danger || (a[i].Action != nil) != (b[i].Action != nil) {
			return false
		}
	}
	return true
}

func trayMenuWindowProc(hwnd, msg, wParam, lParam uintptr) (result uintptr) {
	// 窗口过程由系统回调，panic 不能逃出去，否则整个进程直接退出。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("tray menu wndproc panic: %v", r)
			result = 0
		}
	}()
	p := activePopup
	if p == nil || p.hwnd != hwnd {
		r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
		return r
	}
	mx := int(int16(lParam & 0xffff))
	my := int(int16((lParam >> 16) & 0xffff))
	switch uint32(msg) {
	case wmSetCursor:
		if menuArrowCursor != 0 {
			pSetCursor.Call(menuArrowCursor)
		} else {
			pSetCursor.Call(0)
		}
		return 1
	case wmMouseMove:
		// TME_LEAVE 是一次性的：每次移动都重新请求，鼠标移出窗口时收到 WM_MOUSELEAVE 清掉高亮。
		tme := trackMouseEvent{CbSize: uint32(unsafe.Sizeof(trackMouseEvent{})), DwFlags: tmeLeave, HWndTrack: hwnd}
		pTrackMouseEvent.Call(uintptr(unsafe.Pointer(&tme)))
		p.setHover(p.rowAt(mx, my))
		return 0
	case wmMouseLeave:
		p.setHover(-1)
		return 0
	case wmLButtonDown:
		if !p.contains(mx, my) {
			p.finish(-1)
			return 0
		}
		p.pressed = p.rowAt(mx, my)
		p.redraw()
		return 0
	case wmLButtonUp:
		selected := -1
		if p.pressed >= 0 {
			idx := p.rowAt(mx, my)
			if idx == p.pressed && idx >= 0 && idx < len(p.entries) && p.entries[idx].Action != nil {
				selected = idx
			}
		}
		if selected >= 0 {
			p.finish(selected)
			return 0
		}
		p.pressed = -1
		p.redraw()
		return 0
	case wmRButtonDown:
		p.finish(-1)
		return 0
	case wmKeyDown:
		p.onKey(uint32(wParam))
		return 0
	case wmActivate:
		if uint16(wParam) == 0 { // WA_INACTIVE
			p.finish(-1)
		}
		return 0
	case wmTimer:
		if int(wParam) == trayMenuTimerID {
			p.onTimer()
			return 0
		}
	case wmMouseActivate:
		return maActivate
	case wmEraseBkgnd:
		return 1
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

// showNativeTrayMenu 在鼠标附近弹出卡片式托盘菜单；refresh 返回实时菜单项，
// 菜单打开期间定时刷新文字。KeepOpen 的项选中后菜单保持打开（原位重新弹出）。
func showNativeTrayMenu(refresh func() []trayMenuEntry) {
	if refresh == nil {
		return
	}
	if !trayMenuShowMu.TryLock() {
		return
	}
	defer trayMenuShowMu.Unlock()
	// 菜单绘制 / 消息循环出异常只收起菜单，不能让托盘宿主跟着退出。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("tray menu panic: %v", r)
		}
	}()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ensureTrayMenuClass()
	hInst, _, _ := pGetModuleHandleW.Call(0)
	hwnd, _, _ := pCreateWindowExW.Call(
		wsExLayered|wsExToolWindow|wsExTopmost,
		uintptr(unsafe.Pointer(trayMenuClassName)),
		uintptr(unsafe.Pointer(trayMenuClassName)),
		wsPopup,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		return
	}
	p := &trayMenuPopup{hwnd: hwnd, refresh: refresh, hover: -1, pressed: -1, result: -1}
	activePopup = p
	defer func() {
		p.cleanup()
		activePopup = nil
	}()

	var pt winPoint
	pGetCursorPosM.Call(uintptr(unsafe.Pointer(&pt)))
	p.anchor = pt
	p.work = monitorWorkArea(pt)
	p.scale = menuScaleForPoint(pt)
	p.fonts = newMenuFonts(p.scale)
	if p.fonts == nil {
		return
	}

	trayMenuShowing.Store(true)
	defer trayMenuShowing.Store(false)

	for {
		entries := refresh()
		if len(entries) == 0 {
			return
		}
		p.entries = entries
		p.hover = -1
		p.pressed = -1
		p.done = false
		p.result = -1
		if !p.render() {
			return
		}
		// 不调 SetCapture：鼠标被捕获时系统会把悬停光标换成漏斗且不发 WM_SETCURSOR。
		// 点菜单外时对方窗口被激活，菜单收到 WM_ACTIVATE(WA_INACTIVE) 自动收起。
		pShowWindow.Call(hwnd, swShow)
		pSetForegroundWindow.Call(hwnd)
		pSetFocus.Call(hwnd)
		pSetTimer.Call(hwnd, trayMenuTimerID, 120, 0)

		for !p.done {
			var m trayMsg
			r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				p.done = true
				p.result = -1
				break
			}
			pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
		trayMenuLastClose.Store(time.Now().UnixNano())
		if p.result < 0 || p.result >= len(p.entries) {
			return
		}
		entry := p.entries[p.result]
		if entry.Action != nil {
			entry.Action()
		}
		if !entry.KeepOpen {
			return
		}
	}
}
