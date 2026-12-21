package main

import (
	"encoding/hex"
	"fmt"
	"image"
	"sort"

	"gocv.io/x/gocv"
)

type match struct {
	X, Y  float64 // центр найденного фрагмента в координатах страницы
	Score float64 // 0..1, чем выше — тем точнее
}

// findTemplate ищет картинку-образец на скриншоте (PNG) методом normalized cross-correlation.
func findTemplate(screenshotPNG []byte, templatePath string) (match, error) {
	img, err := gocv.IMDecode(screenshotPNG, gocv.IMReadColor)
	if err != nil {
		return match{}, err
	}
	defer img.Close()

	tmpl := gocv.IMRead(templatePath, gocv.IMReadColor)
	if tmpl.Empty() {
		return match{}, fmt.Errorf("не удалось прочитать образец %s", templatePath)
	}
	defer tmpl.Close()
	if tmpl.Cols() > img.Cols() || tmpl.Rows() > img.Rows() {
		return match{}, fmt.Errorf("образец %s больше скриншота", templatePath)
	}

	result := gocv.NewMat()
	defer result.Close()
	mask := gocv.NewMat()
	defer mask.Close()
	gocv.MatchTemplate(img, tmpl, &result, gocv.TmCcoeffNormed, mask)
	_, maxVal, _, maxLoc := gocv.MinMaxLoc(result)
	return match{
		X:     float64(maxLoc.X + tmpl.Cols()/2),
		Y:     float64(maxLoc.Y + tmpl.Rows()/2),
		Score: float64(maxVal),
	}, nil
}

// shot — кадр игры для бота: серый, в исходном размере и уменьшенный для сравнения.
type shot struct {
	gray  gocv.Mat
	small gocv.Mat // 160x90
}

func decodeShot(img []byte) (*shot, error) {
	color, err := gocv.IMDecode(img, gocv.IMReadColor)
	if err != nil {
		return nil, err
	}
	defer color.Close()
	if color.Empty() {
		return nil, fmt.Errorf("пустой кадр")
	}
	return newShot(color), nil
}

func newShot(color gocv.Mat) *shot {
	s := &shot{gray: gocv.NewMat(), small: gocv.NewMat()}
	gocv.CvtColor(color, &s.gray, gocv.ColorBGRToGray)
	gocv.Resize(s.gray, &s.small, image.Pt(160, 90), 0, 0, gocv.InterpolationArea)
	return s
}

func (s *shot) Close() {
	s.gray.Close()
	s.small.Close()
}

func (s *shot) size() (int, int) { return s.gray.Cols(), s.gray.Rows() }

// diffRatio — доля пикселей, заметно изменившихся между кадрами (0..1).
func diffRatio(a, b *shot) float64 {
	d := gocv.NewMat()
	defer d.Close()
	gocv.AbsDiff(a.small, b.small, &d)
	gocv.Threshold(d, &d, 25, 255, gocv.ThresholdBinary)
	return float64(gocv.CountNonZero(d)) / float64(d.Rows()*d.Cols())
}

// hash — грубый отпечаток экрана (16x9, 4 уровня яркости): одинаков для «того же экрана»
// с небольшими анимациями и разный для другого меню/уровня.
func (s *shot) hash() string {
	t := gocv.NewMat()
	defer t.Close()
	gocv.Resize(s.small, &t, image.Pt(16, 9), 0, 0, gocv.InterpolationArea)
	buf := make([]byte, 0, 36)
	var cur byte
	for i := 0; i < 16*9; i++ {
		cur = cur<<2 | t.GetUCharAt(i/16, i%16)>>6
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
	blur, edges := gocv.NewMat(), gocv.NewMat()
	defer blur.Close()
	defer edges.Close()
	gocv.GaussianBlur(s.gray, &blur, image.Pt(5, 5), 0, 0, gocv.BorderDefault)
	gocv.Canny(blur, &edges, 40, 120)
	kernel := gocv.GetStructuringElement(gocv.MorphRect, image.Pt(5, 5))
	defer kernel.Close()
	gocv.Dilate(edges, &edges, kernel)

	contours := gocv.FindContours(edges, gocv.RetrievalExternal, gocv.ChainApproxSimple)
	defer contours.Close()
	total := float64(w * h)
	var out []image.Rectangle
	for i := 0; i < contours.Size(); i++ {
		c := contours.At(i)
		rect := gocv.BoundingRect(c)
		area := float64(rect.Dx() * rect.Dy())
		if area/total < 0.002 || area/total > 0.15 {
			continue
		}
		aspect := float64(rect.Dx()) / float64(rect.Dy())
		if aspect < 0.25 || aspect > 8 {
			continue
		}
		if gocv.ContourArea(c)/area < 0.5 { // не прямоугольник/круг, а «рваная» форма
			continue
		}
		out = append(out, rect)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dx()*out[i].Dy() > out[j].Dx()*out[j].Dy() })
	return out[:min(len(out), 30)]
}
