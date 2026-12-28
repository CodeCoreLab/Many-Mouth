package main

import (
	"math"
	"strconv"
	"sync"
)

// 托盘菜单图标：几何数据直接取自站点管理台使用的 lucide-react v0.468.0
// （web/admin/node_modules/lucide-react/dist/esm/icons），按 24x24 网格、
// stroke-width 2、圆头圆角描边光栅化，与网页端图标保持一致。

// lucideElement 对应 lucide 图标源文件里的单个 SVG 元素。
// tag 为 path / circle / line / polyline / polygon，data 为对应元素的原始属性值。
type lucideElement struct {
	tag  string
	data string
}

var lucideIconElements = map[trayMenuIcon][]lucideElement{
	trayIconPlay: {
		{tag: "polygon", data: "6 3 20 12 6 21 6 3"},
	},
	trayIconDownload: {
		{tag: "path", data: "M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"},
		{tag: "polyline", data: "7 10 12 15 17 10"},
		{tag: "line", data: "12 15 12 3"},
	},
	trayIconClock: {
		{tag: "circle", data: "12 12 10"},
		{tag: "polyline", data: "12 6 12 12 16 14"},
	},
	trayIconCheck: {
		{tag: "path", data: "M20 6 9 17l-5-5"},
	},
	trayIconRestart: {
		{tag: "path", data: "M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8"},
		{tag: "path", data: "M21 3v5h-5"},
	},
	trayIconPower: {
		{tag: "path", data: "M12 2v10"},
		{tag: "path", data: "M18.4 6.6a9 9 0 1 1-12.77.04"},
	},
}

var (
	lucideSpecOnce sync.Once
	lucideSpecs    map[trayMenuIcon]iconSpec
)

// iconSpecFor 返回图标对应的一组 24x24 网格折线（描边用），首次调用时解析并缓存。
func iconSpecFor(icon trayMenuIcon) iconSpec {
	lucideSpecOnce.Do(func() {
		lucideSpecs = make(map[trayMenuIcon]iconSpec, len(lucideIconElements))
		for id, elems := range lucideIconElements {
			lucideSpecs[id] = buildLucideSpec(elems)
		}
	})
	return lucideSpecs[icon]
}

func buildLucideSpec(elems []lucideElement) iconSpec {
	var spec iconSpec
	for _, e := range elems {
		switch e.tag {
		case "path":
			spec.lines = append(spec.lines, parseLucidePath(e.data)...)
		case "polyline":
			if pts := lucidePolyline(e.data); len(pts) > 1 {
				spec.lines = append(spec.lines, pts)
			}
		case "polygon":
			if pts := lucidePolyline(e.data); len(pts) > 1 {
				spec.lines = append(spec.lines, pts)
			}
		case "line":
			if nums := lucideNumbers(e.data); len(nums) >= 4 {
				spec.lines = append(spec.lines, []iconPt{
					{float32(nums[0]), float32(nums[1])},
					{float32(nums[2]), float32(nums[3])},
				})
			}
		case "circle":
			if nums := lucideNumbers(e.data); len(nums) >= 3 {
				cx, cy, r := nums[0], nums[1], nums[2]
				const steps = 48
				pts := make([]iconPt, 0, steps+1)
				for i := 0; i <= steps; i++ {
					a := 2 * math.Pi * float64(i) / steps
					pts = append(pts, iconPt{float32(cx + r*math.Cos(a)), float32(cy + r*math.Sin(a))})
				}
				spec.lines = append(spec.lines, pts)
			}
		}
	}
	return spec
}

// lucidePolyline 解析 polyline / polygon 的 points 字符串。
func lucidePolyline(points string) []iconPt {
	nums := lucideNumbers(points)
	if len(nums) < 4 {
		return nil
	}
	pts := make([]iconPt, 0, len(nums)/2)
	for i := 0; i+1 < len(nums); i += 2 {
		pts = append(pts, iconPt{float32(nums[i]), float32(nums[i+1])})
	}
	return pts
}

func lucideNumbers(data string) []float64 {
	sc := &lucideScanner{s: data}
	var out []float64
	for sc.hasNumber() {
		out = append(out, sc.number())
	}
	return out
}

// ---------- SVG path 解析 ----------

type lucideScanner struct {
	s string
	i int
}

func (p *lucideScanner) skipSeparators() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\n', '\r', ',':
			p.i++
		default:
			return
		}
	}
}

func (p *lucideScanner) peekCommand() (byte, bool) {
	p.skipSeparators()
	if p.i >= len(p.s) {
		return 0, false
	}
	c := p.s[p.i]
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
		return c, true
	}
	return 0, false
}

func (p *lucideScanner) hasNumber() bool {
	p.skipSeparators()
	if p.i >= len(p.s) {
		return false
	}
	c := p.s[p.i]
	return (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
}

// number 读一个 SVG 数值；SVG 允许 "-12.77.04" 这样紧挨的两个数值，遇到第二个小数点会停下。
func (p *lucideScanner) number() float64 {
	p.skipSeparators()
	start := p.i
	if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
		p.i++
	}
	for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
	}
	if p.i < len(p.s) && p.s[p.i] == '.' {
		p.i++
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
		}
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		j := p.i + 1
		if j < len(p.s) && (p.s[j] == '+' || p.s[j] == '-') {
			j++
		}
		if j < len(p.s) && p.s[j] >= '0' && p.s[j] <= '9' {
			p.i = j
			for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
				p.i++
			}
		}
	}
	v, _ := strconv.ParseFloat(p.s[start:p.i], 64)
	return v
}

// parseLucidePath 把 SVG path 的 d 属性展开成折线（每段子路径一条折线）。
// 支持 lucide 图标里出现的 M/L/H/V/C/S/A/Z 及其相对写法。
func parseLucidePath(d string) [][]iconPt {
	sc := &lucideScanner{s: d}
	var lines [][]iconPt
	var poly []iconPt
	var curX, curY, startX, startY float64
	var lastCtrlX, lastCtrlY float64
	var cmd, lastCmd byte

	flush := func() {
		if len(poly) > 1 {
			lines = append(lines, poly)
		}
		poly = nil
	}
	moveTo := func(x, y float64) {
		flush()
		curX, curY = x, y
		startX, startY = x, y
		poly = append(poly, iconPt{float32(x), float32(y)})
	}
	lineTo := func(x, y float64) {
		poly = append(poly, iconPt{float32(x), float32(y)})
		curX, curY = x, y
	}

	for {
		if c, ok := sc.peekCommand(); ok {
			sc.i++
			cmd = c
		} else if !sc.hasNumber() {
			break
		}
		switch cmd {
		case 'M', 'm':
			x := sc.number()
			y := sc.number()
			if cmd == 'm' {
				x += curX
				y += curY
			}
			moveTo(x, y)
			// 后续坐标对按 L/l 处理
			if cmd == 'm' {
				cmd = 'l'
			} else {
				cmd = 'L'
			}
		case 'L', 'l':
			x := sc.number()
			y := sc.number()
			if cmd == 'l' {
				x += curX
				y += curY
			}
			lineTo(x, y)
		case 'H', 'h':
			x := sc.number()
			if cmd == 'h' {
				x += curX
			}
			lineTo(x, curY)
		case 'V', 'v':
			y := sc.number()
			if cmd == 'v' {
				y += curY
			}
			lineTo(curX, y)
		case 'C', 'c':
			x1, y1 := sc.number(), sc.number()
			x2, y2 := sc.number(), sc.number()
			x, y := sc.number(), sc.number()
			if cmd == 'c' {
				x1 += curX
				y1 += curY
				x2 += curX
				y2 += curY
				x += curX
				y += curY
			}
			appendCubic(&poly, curX, curY, x1, y1, x2, y2, x, y)
			lastCtrlX, lastCtrlY = x2, y2
			curX, curY = x, y
		case 'S', 's':
			x2, y2 := sc.number(), sc.number()
			x, y := sc.number(), sc.number()
			if cmd == 's' {
				x2 += curX
				y2 += curY
				x += curX
				y += curY
			}
			x1, y1 := curX, curY
			if lastCmd == 'C' || lastCmd == 'c' || lastCmd == 'S' || lastCmd == 's' {
				x1 = 2*curX - lastCtrlX
				y1 = 2*curY - lastCtrlY
			}
			appendCubic(&poly, curX, curY, x1, y1, x2, y2, x, y)
			lastCtrlX, lastCtrlY = x2, y2
			curX, curY = x, y
		case 'A', 'a':
			rx, ry := sc.number(), sc.number()
			rot := sc.number()
			largeArc := sc.number() != 0
			sweep := sc.number() != 0
			x, y := sc.number(), sc.number()
			if cmd == 'a' {
				x += curX
				y += curY
			}
			appendArc(&poly, curX, curY, rx, ry, rot, largeArc, sweep, x, y)
			curX, curY = x, y
		case 'Z', 'z':
			lineTo(startX, startY)
		default:
			flush()
			return lines
		}
		lastCmd = cmd
	}
	flush()
	return lines
}

// appendCubic 把三次贝塞尔曲线按长度估算步数展开成折线。
func appendCubic(poly *[]iconPt, x0, y0, x1, y1, x2, y2, x3, y3 float64) {
	approx := math.Hypot(x1-x0, y1-y0) + math.Hypot(x2-x1, y2-y1) + math.Hypot(x3-x2, y3-y2)
	steps := min(max(int(math.Ceil(approx/2)), 4), 32)
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		mt := 1 - t
		bx := mt*mt*mt*x0 + 3*mt*mt*t*x1 + 3*mt*t*t*x2 + t*t*t*x3
		by := mt*mt*mt*y0 + 3*mt*mt*t*y1 + 3*mt*t*t*y2 + t*t*t*y3
		*poly = append(*poly, iconPt{float32(bx), float32(by)})
	}
}

// appendArc 按 SVG 端点参数转圆心参数后展开圆弧。
func appendArc(poly *[]iconPt, x0, y0, rx, ry, rotDeg float64, largeArc, sweep bool, x, y float64) {
	if x0 == x && y0 == y {
		return
	}
	rx, ry = math.Abs(rx), math.Abs(ry)
	if rx == 0 || ry == 0 {
		*poly = append(*poly, iconPt{float32(x), float32(y)})
		return
	}
	phi := rotDeg * math.Pi / 180
	cosPhi, sinPhi := math.Cos(phi), math.Sin(phi)

	dx := (x0 - x) / 2
	dy := (y0 - y) / 2
	x1p := cosPhi*dx + sinPhi*dy
	y1p := -sinPhi*dx + cosPhi*dy

	// 半径小于起点到终点距离一半时，按比例放大半径。
	lam := x1p*x1p/(rx*rx) + y1p*y1p/(ry*ry)
	if lam > 1 {
		scale := math.Sqrt(lam)
		rx *= scale
		ry *= scale
	}

	rx2, ry2 := rx*rx, ry*ry
	x1p2, y1p2 := x1p*x1p, y1p*y1p
	num := rx2*ry2 - rx2*y1p2 - ry2*x1p2
	den := rx2*y1p2 + ry2*x1p2
	coef := 0.0
	if den > 0 && num > 0 {
		coef = math.Sqrt(num / den)
	}
	if largeArc == sweep {
		coef = -coef
	}
	cxp := coef * rx * y1p / ry
	cyp := -coef * ry * x1p / rx

	cx := cosPhi*cxp - sinPhi*cyp + (x0+x)/2
	cy := sinPhi*cxp + cosPhi*cyp + (y0+y)/2

	ux := (x1p - cxp) / rx
	uy := (y1p - cyp) / ry
	vx := (-x1p - cxp) / rx
	vy := (-y1p - cyp) / ry
	startAngle := math.Atan2(uy, ux)
	delta := math.Atan2(ux*vy-uy*vx, ux*vx+uy*vy)
	if !sweep && delta > 0 {
		delta -= 2 * math.Pi
	} else if sweep && delta < 0 {
		delta += 2 * math.Pi
	}

	steps := min(max(int(math.Ceil(math.Abs(delta)/(math.Pi/16))), 4), 48)
	for i := 1; i <= steps; i++ {
		a := startAngle + delta*float64(i)/float64(steps)
		px := math.Cos(a) * rx
		py := math.Sin(a) * ry
		gx := cosPhi*px - sinPhi*py + cx
		gy := sinPhi*px + cosPhi*py + cy
		*poly = append(*poly, iconPt{float32(gx), float32(gy)})
	}
}
