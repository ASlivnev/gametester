package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"sort"
)

// Зрение бота на чистом Go (без OpenCV и cgo — собирается одинаково под Linux и Windows).
// Алгоритмы повторяют то, что раньше делал OpenCV: серый по BT.601 с теми же целыми коэффициентами,
// уменьшение INTER_AREA, Гаусс 5x5, Canny 40/120, внешние контуры, TM_CCOEFF_NORMED.

type match struct {
	X, Y  float64 // центр найденного фрагмента в координатах страницы
	Score float64 // 0..1, чем выше — тем точнее
}

// gray — 8-битное серое изображение.
type gray struct {
	w, h int
	pix  []uint8
}

func newGray(w, h int) *gray { return &gray{w: w, h: h, pix: make([]uint8, w*h)} }

// grayOf переводит область картинки в серое: Y = (4899·R + 9617·G + 1868·B + 8192) >> 14, как cv::cvtColor.
func grayOf(img image.Image, r image.Rectangle) *gray {
	r = r.Intersect(img.Bounds())
	g := newGray(r.Dx(), r.Dy())
	lum := func(R, G, B uint32) uint8 { return uint8((4899*R + 9617*G + 1868*B + 8192) >> 14) }
	switch m := img.(type) {
	case *image.YCbCr:
		if m.SubsampleRatio == image.YCbCrSubsampleRatio420 {
			// Как libjpeg (её использовал OpenCV): «плавное» восстановление цвета 4:2:0 и её таблицы YCbCr→RGB.
			// Иначе отпечатки экранов, накопленные ботом, немного разъезжаются с новыми.
			cbRow, crRow := make([]int, g.w), make([]int, g.w)
			for y := 0; y < g.h; y++ {
				py := r.Min.Y + y
				fancy420Row(m, m.Cb, py, r.Min.X, cbRow)
				fancy420Row(m, m.Cr, py, r.Min.X, crRow)
				yrow := m.Y[m.YOffset(r.Min.X, py):]
				out := g.pix[y*g.w : (y+1)*g.w]
				for x := range out {
					R, G, B := jpegRGB(int(yrow[x]), cbRow[x], crRow[x])
					out[x] = lum(R, G, B)
				}
			}
			break
		}
		for y := 0; y < g.h; y++ {
			for x := 0; x < g.w; x++ {
				px, py := r.Min.X+x, r.Min.Y+y
				ci := m.COffset(px, py)
				R, G, B := color.YCbCrToRGB(m.Y[m.YOffset(px, py)], m.Cb[ci], m.Cr[ci])
				g.pix[y*g.w+x] = lum(uint32(R), uint32(G), uint32(B))
			}
		}
	case *image.RGBA:
		for y := 0; y < g.h; y++ {
			o := m.PixOffset(r.Min.X, r.Min.Y+y)
			for x := 0; x < g.w; x++ {
				p := m.Pix[o+4*x:]
				g.pix[y*g.w+x] = lum(uint32(p[0]), uint32(p[1]), uint32(p[2]))
			}
		}
	case *image.NRGBA:
		for y := 0; y < g.h; y++ {
			o := m.PixOffset(r.Min.X, r.Min.Y+y)
			for x := 0; x < g.w; x++ {
				p := m.Pix[o+4*x:]
				g.pix[y*g.w+x] = lum(uint32(p[0]), uint32(p[1]), uint32(p[2]))
			}
		}
	default:
		for y := 0; y < g.h; y++ {
			for x := 0; x < g.w; x++ {
				R, G, B, _ := img.At(r.Min.X+x, r.Min.Y+y).RGBA()
				g.pix[y*g.w+x] = lum(R>>8, G>>8, B>>8)
			}
		}
	}
	return g
}

// fancy420Row — строка py цветового канала 4:2:0, восстановленная как в libjpeg (h2v2_fancy_upsample):
// треугольный фильтр 9/16, 3/16, 3/16, 1/16; на краях — повтор крайнего ряда. Пишет len(out) значений с x0.
func fancy420Row(m *image.YCbCr, plane []uint8, py, x0 int, out []int) {
	b := m.Bounds()
	cw := (b.Max.X+1)/2 - b.Min.X/2
	ch := (b.Max.Y+1)/2 - b.Min.Y/2
	cy := py/2 - b.Min.Y/2
	ny := cy + 1 // ближайший второй ряд: сверху для чётной строки, снизу для нечётной
	if (py-b.Min.Y)%2 == 0 {
		ny = cy - 1
	}
	ny = min(max(ny, 0), ch-1)
	r0, r1 := plane[cy*m.CStride:], plane[ny*m.CStride:]
	col := func(c int) int { return 3*int(r0[c]) + int(r1[c]) }
	for i := range out {
		x := x0 + i
		cx := x/2 - b.Min.X/2
		this := col(cx)
		switch {
		case (x-b.Min.X)%2 == 0 && cx == 0:
			out[i] = (this*4 + 8) >> 4
		case (x-b.Min.X)%2 == 0:
			out[i] = (this*3 + col(cx-1) + 8) >> 4
		case cx >= cw-1:
			out[i] = (this*4 + 7) >> 4
		default:
			out[i] = (this*3 + col(cx+1) + 7) >> 4
		}
	}
}

// jpegRGB — YCbCr→RGB по таблицам libjpeg (jdcolor.c, 16 бит дробной части).
func jpegRGB(y, cb, cr int) (uint32, uint32, uint32) {
	const half = 1 << 15                                   // ONE_HALF
	const crR, cbG, crG, cbB = 91881, 22554, 46802, 116130 // FIX(1.40200), FIX(0.34414), FIX(0.71414), FIX(1.77200)
	cb, cr = cb-128, cr-128
	r := y + (crR*cr+half)>>16
	g := y + (-cbG*cb+half-crG*cr)>>16
	bb := y + (cbB*cb+half)>>16
	clamp := func(v int) uint32 { return uint32(min(max(v, 0), 255)) }
	return clamp(r), clamp(g), clamp(bb)
}

// areaTab — веса уменьшения «по площади» (cv::INTER_AREA): какие исходные пиксели и с какой долей
// попадают в каждый пиксель результата.
type areaW struct {
	i int
	w float64
}

func areaTab(src, dst int) [][]areaW {
	s := float64(src) / float64(dst)
	tab := make([][]areaW, dst)
	for d := range tab {
		f0, f1 := float64(d)*s, float64(d+1)*s
		for i := int(f0); i < src && float64(i) < f1; i++ {
			if ov := math.Min(f1, float64(i+1)) - math.Max(f0, float64(i)); ov > 1e-9 {
				tab[d] = append(tab[d], areaW{i, ov / s})
			}
		}
	}
	return tab
}

func resizeArea(src *gray, dw, dh int) *gray {
	tx, ty := areaTab(src.w, dw), areaTab(src.h, dh)
	tmp := make([]float64, src.h*dw) // сначала по горизонтали
	for y := 0; y < src.h; y++ {
		row := src.pix[y*src.w:]
		for x, ws := range tx {
			var v float64
			for _, a := range ws {
				v += float64(row[a.i]) * a.w
			}
			tmp[y*dw+x] = v
		}
	}
	out := newGray(dw, dh)
	for y, ws := range ty {
		for x := 0; x < dw; x++ {
			var v float64
			for _, a := range ws {
				v += tmp[a.i*dw+x] * a.w
			}
			out.pix[y*dw+x] = uint8(math.Min(255, math.Max(0, math.RoundToEven(v))))
		}
	}
	return out
}

// shot — кадр игры для бота: серый, в исходном размере и уменьшенный для сравнения.
type shot struct {
	gray  *gray
	small *gray // 160x90
}

func decodeShot(data []byte) (*shot, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return shotOf(img, img.Bounds())
}

// shotOf — кадр из области картинки.
func shotOf(img image.Image, r image.Rectangle) (*shot, error) {
	g := grayOf(img, r)
	if g.w == 0 || g.h == 0 {
		return nil, fmt.Errorf("пустой кадр")
	}
	return &shot{gray: g, small: resizeArea(g, 160, 90)}, nil
}

func (s *shot) Close() {} // память освобождает сборщик мусора; метод оставлен для симметрии с вызовами

func (s *shot) size() (int, int) { return s.gray.w, s.gray.h }

// diffRatio — доля пикселей, заметно изменившихся между кадрами (0..1).
func diffRatio(a, b *shot) float64 {
	n := 0
	for i, v := range a.small.pix {
		d := int(v) - int(b.small.pix[i])
		if d > 25 || d < -25 {
			n++
		}
	}
	return float64(n) / float64(len(a.small.pix))
}

// hash — грубый отпечаток экрана (16x9, 4 уровня яркости): одинаков для «того же экрана»
// с небольшими анимациями и разный для другого меню/уровня.
func (s *shot) hash() string {
	t := resizeArea(s.small, 16, 9)
	buf := make([]byte, 0, 36)
	var cur byte
	for i := 0; i < 16*9; i++ {
		cur = cur<<2 | t.pix[i]>>6
		if i%4 == 3 {
			buf = append(buf, cur)
			cur = 0
		}
	}
	return hex.EncodeToString(buf)
}

// buttons ищет на кадре элементы, похожие на кнопки и плитки: замкнутые контуры
// разумного размера и формы. Координаты — в пикселях кадра.
func (s *shot) buttons() []image.Rectangle {
	w, h := s.size()
	edges := dilate5(canny(blur5(s.gray), 40, 120))
	total := float64(w * h)
	var out []image.Rectangle
	for _, c := range outerShapes(edges) {
		area := float64(c.rect.Dx() * c.rect.Dy())
		if area/total < 0.002 || area/total > 0.15 {
			continue
		}
		aspect := float64(c.rect.Dx()) / float64(c.rect.Dy())
		if aspect < 0.25 || aspect > 8 {
			continue
		}
		if c.area/area < 0.5 { // не прямоугольник/круг, а «рваная» форма
			continue
		}
		out = append(out, c.rect)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dx()*out[i].Dy() > out[j].Dx()*out[j].Dy() })
	return out[:min(len(out), 30)]
}

// reflect101 — индекс за краем, отражённый без повтора крайнего пикселя (BORDER_REFLECT_101).
func reflect101(i, n int) int {
	if n == 1 {
		return 0
	}
	for i < 0 || i >= n {
		if i < 0 {
			i = -i
		} else {
			i = 2*n - 2 - i
		}
	}
	return i
}

// blur5 — Гаусс 5x5 с ядром [1 4 6 4 1]/16 (так OpenCV считает GaussianBlur 5x5 при sigma = 0).
func blur5(g *gray) *gray {
	k := [5]int{1, 4, 6, 4, 1}
	w, h := g.w, g.h
	tmp := make([]int, w*h)
	for y := 0; y < h; y++ {
		row, t := g.pix[y*w:(y+1)*w], tmp[y*w:(y+1)*w]
		for x := 0; x < w; x++ {
			if x >= 2 && x < w-2 {
				t[x] = int(row[x-2]) + 4*int(row[x-1]) + 6*int(row[x]) + 4*int(row[x+1]) + int(row[x+2])
				continue
			}
			v := 0
			for j := -2; j <= 2; j++ {
				v += k[j+2] * int(row[reflect101(x+j, w)])
			}
			t[x] = v
		}
	}
	out := newGray(w, h)
	for y := 0; y < h; y++ {
		o := out.pix[y*w : (y+1)*w]
		if y >= 2 && y < h-2 {
			a, b, c, d, e := tmp[(y-2)*w:], tmp[(y-1)*w:], tmp[y*w:], tmp[(y+1)*w:], tmp[(y+2)*w:]
			for x := range o {
				o[x] = uint8((a[x] + 4*b[x] + 6*c[x] + 4*d[x] + e[x] + 128) >> 8)
			}
			continue
		}
		for x := range o {
			v := 0
			for j := -2; j <= 2; j++ {
				v += k[j+2] * tmp[reflect101(y+j, h)*w+x]
			}
			o[x] = uint8((v + 128) >> 8)
		}
	}
	return out
}

// canny — границы (255) по Кэнни: Собель 3x3, |gx|+|gy|, подавление немаксимумов, гистерезис.
func canny(g *gray, low, high int) *gray {
	w, h := g.w, g.h
	px := func(x, y int) int {
		x, y = min(max(x, 0), w-1), min(max(y, 0), h-1) // BORDER_REPLICATE
		return int(g.pix[y*w+x])
	}
	gx, gy, mag := make([]int16, w*h), make([]int16, w*h), make([]int16, w*h) // |Собель| ≤ 1020, сумма ≤ 2040
	p := g.pix
	for y := 0; y < h; y++ {
		inner := y > 0 && y < h-1
		for x := 0; x < w; x++ {
			i := y*w + x
			var dx, dy int
			if inner && x > 0 && x < w-1 {
				a, b, c := int(p[i-w-1]), int(p[i-w]), int(p[i-w+1])
				d, f := int(p[i-1]), int(p[i+1])
				e, gg, hh := int(p[i+w-1]), int(p[i+w]), int(p[i+w+1])
				dx = c + 2*f + hh - a - 2*d - e
				dy = e + 2*gg + hh - a - 2*b - c
			} else {
				dx = px(x+1, y-1) + 2*px(x+1, y) + px(x+1, y+1) - px(x-1, y-1) - 2*px(x-1, y) - px(x-1, y+1)
				dy = px(x-1, y+1) + 2*px(x, y+1) + px(x+1, y+1) - px(x-1, y-1) - 2*px(x, y-1) - px(x+1, y-1)
			}
			gx[i], gy[i] = int16(dx), int16(dy)
			mag[i] = int16(abs(dx) + abs(dy))
		}
	}
	const tg22 = 13573          // tan(22.5°)·2^15
	state := make([]uint8, w*h) // 0 — нет, 1 — слабая граница, 2 — сильная
	var stack []int
	lo, hi := int16(low), int16(high)
	for y := 1; y < h-1; y++ {
		for x := 1; x < w-1; x++ {
			i := y*w + x
			m := mag[i]
			if m <= lo {
				continue
			}
			ax, ay := abs(int(gx[i])), abs(int(gy[i]))<<15
			t22 := ax * tg22
			var ok bool
			switch {
			case ay < t22: // граница вертикальная — сравниваем с соседями слева/справа
				ok = m > mag[i-1] && m >= mag[i+1]
			case ay > t22+(ax<<16): // горизонтальная
				ok = m > mag[i-w] && m >= mag[i+w]
			default:
				s := 1
				if (gx[i] ^ gy[i]) < 0 {
					s = -1
				}
				ok = m > mag[i-w-s] && m > mag[i+w+s]
			}
			if !ok {
				continue
			}
			if m > hi {
				state[i] = 2
				stack = append(stack, i)
			} else {
				state[i] = 1
			}
		}
	}
	out := newGray(w, h)
	for len(stack) > 0 {
		i := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if out.pix[i] != 0 {
			continue
		}
		out.pix[i] = 255
		x, y := i%w, i/w
		for dy := -1; dy <= 1; dy++ {
			for dx := -1; dx <= 1; dx++ {
				nx, ny := x+dx, y+dy
				if nx < 0 || ny < 0 || nx >= w || ny >= h {
					continue
				}
				if j := ny*w + nx; state[j] != 0 && out.pix[j] == 0 {
					stack = append(stack, j)
				}
			}
		}
	}
	return out
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// dilate5 — расширение прямоугольником 5x5 (за краем ничего нет). Картинка двухцветная (0/255),
// поэтому достаточно скользящего счётчика непустых пикселей в окне.
func dilate5(g *gray) *gray {
	w, h := g.w, g.h
	tmp := newGray(w, h)
	for y := 0; y < h; y++ {
		row, o := g.pix[y*w:(y+1)*w], tmp.pix[y*w:(y+1)*w]
		n := 0
		for x := 0; x < min(2, w); x++ {
			if row[x] != 0 {
				n++
			}
		}
		for x := 0; x < w; x++ {
			if x+2 < w && row[x+2] != 0 {
				n++
			}
			if x-3 >= 0 && row[x-3] != 0 {
				n--
			}
			if n > 0 {
				o[x] = 255
			}
		}
	}
	out := newGray(w, h)
	cnt := make([]int32, w)
	for y := 0; y < min(2, h); y++ {
		for x, v := range tmp.pix[y*w : (y+1)*w] {
			if v != 0 {
				cnt[x]++
			}
		}
	}
	for y := 0; y < h; y++ {
		if y+2 < h {
			for x, v := range tmp.pix[(y+2)*w : (y+3)*w] {
				if v != 0 {
					cnt[x]++
				}
			}
		}
		if y-3 >= 0 {
			for x, v := range tmp.pix[(y-3)*w : (y-2)*w] {
				if v != 0 {
					cnt[x]--
				}
			}
		}
		o := out.pix[y*w : (y+1)*w]
		for x, c := range cnt {
			if c > 0 {
				o[x] = 255
			}
		}
	}
	return out
}

type shape struct {
	rect image.Rectangle
	area float64 // площадь внутри внешнего контура (как cv::contourArea)
}

// outerShapes — внешние контуры (RETR_EXTERNAL): фигура = граница вместе со всем, что она охватывает.
// Фон, достижимый от края кадра (4-связность), — снаружи; остальное делится на фигуры (8-связность).
// Считается на сетке с рамкой в 1 пиксель (рамка — «снаружи»), чтобы не проверять края в циклах.
func outerShapes(edges *gray) []shape {
	w, h := edges.w, edges.h
	W := w + 2
	const (
		bg      = 0
		fg      = 1
		outside = 2
	)
	grid := make([]uint8, W*(h+2))
	for y := 0; y < h; y++ {
		row := edges.pix[y*w : (y+1)*w]
		g := grid[(y+1)*W+1:]
		for x, v := range row {
			if v != 0 {
				g[x] = fg
			}
		}
	}
	for x := 0; x < W; x++ {
		grid[x], grid[(h+1)*W+x] = outside, outside
	}
	for y := 0; y < h+2; y++ {
		grid[y*W], grid[y*W+W-1] = outside, outside
	}
	// Заливка фона снаружи: от рамки внутрь.
	var q []int32
	for y := 1; y <= h; y++ {
		for _, i := range [2]int{y*W + 1, y*W + w} {
			if grid[i] == bg {
				grid[i] = outside
				q = append(q, int32(i))
			}
		}
	}
	for x := 2; x < w; x++ {
		for _, i := range [2]int{W + x, h*W + x} {
			if grid[i] == bg {
				grid[i] = outside
				q = append(q, int32(i))
			}
		}
	}
	n4 := [4]int{-1, 1, -W, W}
	for len(q) > 0 {
		i := int(q[len(q)-1])
		q = q[:len(q)-1]
		for _, d := range n4 {
			if j := i + d; grid[j] == bg {
				grid[j] = outside
				q = append(q, int32(j))
			}
		}
	}
	// Фигуры: всё, что не снаружи (граница и охваченный ею фон), по 8-связности.
	const seen = 3
	n8 := [8]int{-W - 1, -W, -W + 1, -1, 1, W - 1, W, W + 1}
	var out []shape
	for start := W + 1; start < W*(h+1)-1; start++ {
		if c := grid[start]; c == outside || c == seen {
			continue
		}
		minX, minY, maxX, maxY := w, h, -1, -1
		count, border := 0, 0
		grid[start] = seen
		q = append(q[:0], int32(start))
		for len(q) > 0 {
			i := int(q[len(q)-1])
			q = q[:len(q)-1]
			x, y := i%W-1, i/W-1
			count++
			minX, minY, maxX, maxY = min(minX, x), min(minY, y), max(maxX, x), max(maxY, y)
			if grid[i-1] == outside || grid[i+1] == outside || grid[i-W] == outside || grid[i+W] == outside {
				border++
			}
			for _, d := range n8 {
				if j := i + d; grid[j] == bg || grid[j] == fg {
					grid[j] = seen
					q = append(q, int32(j))
				}
			}
		}
		// Контур OpenCV проходит по центрам крайних пикселей — площадь меньше числа пикселей на полпериметра.
		out = append(out, shape{
			rect: image.Rect(minX, minY, maxX+1, maxY+1),
			area: math.Max(0, float64(count)-float64(border)/2),
		})
	}
	return out
}

// --- поиск картинки-образца ---

// planes — цветная картинка как три плоскости float32 (R, G, B).
type planes struct {
	w, h int
	c    [3][]float32
}

func planesOf(img image.Image) *planes {
	b := img.Bounds()
	p := &planes{w: b.Dx(), h: b.Dy()}
	for k := range p.c {
		p.c[k] = make([]float32, p.w*p.h)
	}
	if m, ok := img.(*image.YCbCr); ok && m.SubsampleRatio == image.YCbCrSubsampleRatio420 {
		cbRow, crRow := make([]int, p.w), make([]int, p.w)
		for y := 0; y < p.h; y++ {
			py := b.Min.Y + y
			fancy420Row(m, m.Cb, py, b.Min.X, cbRow)
			fancy420Row(m, m.Cr, py, b.Min.X, crRow)
			yrow := m.Y[m.YOffset(b.Min.X, py):]
			for x := 0; x < p.w; x++ {
				R, G, B := jpegRGB(int(yrow[x]), cbRow[x], crRow[x])
				i := y*p.w + x
				p.c[0][i], p.c[1][i], p.c[2][i] = float32(R), float32(G), float32(B)
			}
		}
		return p
	}
	for y := 0; y < p.h; y++ {
		for x := 0; x < p.w; x++ {
			R, G, B, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			i := y*p.w + x
			p.c[0][i], p.c[1][i], p.c[2][i] = float32(R>>8), float32(G>>8), float32(B>>8)
		}
	}
	return p
}

// shrink уменьшает в f раз усреднением блоков f×f.
func (p *planes) shrink(f int) *planes {
	if f == 1 {
		return p
	}
	q := &planes{w: p.w / f, h: p.h / f}
	inv := 1 / float32(f*f)
	for k := range q.c {
		q.c[k] = make([]float32, q.w*q.h)
		for y := 0; y < q.h; y++ {
			for x := 0; x < q.w; x++ {
				var s float32
				for dy := 0; dy < f; dy++ {
					row := p.c[k][(y*f+dy)*p.w+x*f:]
					for dx := 0; dx < f; dx++ {
						s += row[dx]
					}
				}
				q.c[k][y*q.w+x] = s * inv
			}
		}
	}
	return q
}

// nccScorer считает TM_CCOEFF_NORMED образца t в точке (x, y) картинки p (цветной: суммы по трём каналам).
type nccScorer struct {
	p, t   *planes
	tz     [3][]float32 // образец минус его среднее
	tnorm  float64      // Σ(T−mean)²
	n      float64
	si, sq [3][]float64 // интегральные суммы картинки и квадратов (размер (w+1)×(h+1))
}

func newNCC(p, t *planes) *nccScorer {
	s := &nccScorer{p: p, t: t, n: float64(t.w * t.h)}
	for k := 0; k < 3; k++ {
		var mean float64
		for _, v := range t.c[k] {
			mean += float64(v)
		}
		mean /= s.n
		s.tz[k] = make([]float32, len(t.c[k]))
		for i, v := range t.c[k] {
			d := float64(v) - mean
			s.tz[k][i] = float32(d)
			s.tnorm += d * d
		}
		W := p.w + 1
		s.si[k], s.sq[k] = make([]float64, W*(p.h+1)), make([]float64, W*(p.h+1))
		for y := 0; y < p.h; y++ {
			var rs, rq float64
			for x := 0; x < p.w; x++ {
				v := float64(p.c[k][y*p.w+x])
				rs += v
				rq += v * v
				s.si[k][(y+1)*W+x+1] = s.si[k][y*W+x+1] + rs
				s.sq[k][(y+1)*W+x+1] = s.sq[k][y*W+x+1] + rq
			}
		}
	}
	return s
}

func (s *nccScorer) at(x, y int) float64 {
	W := s.p.w + 1
	box := func(a []float64) float64 {
		x1, y1 := x+s.t.w, y+s.t.h
		return a[y1*W+x1] - a[y*W+x1] - a[y1*W+x] + a[y*W+x]
	}
	var num, inorm float64
	for k := 0; k < 3; k++ {
		sum := box(s.si[k])
		inorm += box(s.sq[k]) - sum*sum/s.n
		tz, img := s.tz[k], s.p.c[k]
		var acc float32
		for ty := 0; ty < s.t.h; ty++ {
			row := img[(y+ty)*s.p.w+x : (y+ty)*s.p.w+x+s.t.w]
			trow := tz[ty*s.t.w : (ty+1)*s.t.w]
			for i, v := range trow {
				acc += v * row[i]
			}
		}
		num += float64(acc)
	}
	d := math.Sqrt(s.tnorm * math.Max(inorm, 0))
	if d < 1e-6 {
		return 0
	}
	return num / d
}

// findTemplate ищет картинку-образец на скриншоте методом normalized cross-correlation:
// сначала грубо на уменьшенных копиях, затем точно в окрестности лучших мест.
func findTemplate(screenshot []byte, templatePath string) (match, error) {
	img, _, err := image.Decode(bytes.NewReader(screenshot))
	if err != nil {
		return match{}, err
	}
	data, err := os.ReadFile(templatePath)
	if err != nil {
		return match{}, fmt.Errorf("не удалось прочитать образец %s: %w", templatePath, err)
	}
	tmplImg, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return match{}, fmt.Errorf("не удалось прочитать образец %s: %w", templatePath, err)
	}
	p, t := planesOf(img), planesOf(tmplImg)
	if t.w > p.w || t.h > p.h {
		return match{}, fmt.Errorf("образец %s больше скриншота", templatePath)
	}
	if newNCC(t, t).tnorm < 1e-9 { // одноцветный образец: OpenCV в этом случае отвечает 1 везде — первое место
		return match{X: float64(t.w / 2), Y: float64(t.h / 2), Score: 1}, nil
	}
	// Пирамида: уровень k — копии, уменьшенные в 2^k раз; на самом мелком — полный перебор,
	// на каждом следующем — уточнение лучших мест в окрестности ±2 пикселя.
	levels := []*nccScorer{newNCC(p, t)}
	for len(levels) < 4 {
		last := levels[len(levels)-1]
		if min(last.t.w, last.t.h)/2 < 12 || last.p.w/2 < 64 {
			break
		}
		levels = append(levels, newNCC(last.p.shrink(2), last.t.shrink(2)))
	}
	type cand struct {
		x, y int
		v    float64
	}
	top := levels[len(levels)-1]
	var cands []cand
	for y := 0; y <= top.p.h-top.t.h; y++ {
		for x := 0; x <= top.p.w-top.t.w; x++ {
			cands = append(cands, cand{x, y, top.at(x, y)})
		}
	}
	// pick — лучшие места, далеко отстоящие друг от друга (одно место — один кандидат).
	pick := func(cands []cand, tw, th, k int) []cand {
		sort.Slice(cands, func(a, b int) bool { return cands[a].v > cands[b].v })
		var out []cand
		for _, c := range cands {
			far := true
			for _, o := range out {
				if abs(c.x-o.x) < tw/2+1 && abs(c.y-o.y) < th/2+1 {
					far = false
					break
				}
			}
			if far {
				if out = append(out, c); len(out) == k {
					break
				}
			}
		}
		return out
	}
	picked := pick(cands, top.t.w, top.t.h, 16)
	for lv := len(levels) - 2; lv >= 0; lv-- {
		sc := levels[lv]
		var next []cand
		for _, c := range picked {
			best := cand{v: math.Inf(-1)}
			for y := max(2*c.y-2, 0); y <= min(2*c.y+2, sc.p.h-sc.t.h); y++ {
				for x := max(2*c.x-2, 0); x <= min(2*c.x+2, sc.p.w-sc.t.w); x++ {
					if v := sc.at(x, y); v > best.v {
						best = cand{x, y, v}
					}
				}
			}
			next = append(next, best)
		}
		picked = pick(next, sc.t.w, sc.t.h, 16)
	}
	best := picked[0]
	return match{X: float64(best.x + t.w/2), Y: float64(best.y + t.h/2), Score: best.v}, nil
}
