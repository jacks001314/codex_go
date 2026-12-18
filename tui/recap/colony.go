package recap

import "math"

type colonyPicture struct{ pixels []RGB }

func (p *colonyPicture) dot(x, y int, color RGB, alpha float64) {
	if x < 0 || y < 0 || x >= OceanWidth || y >= OceanHeight || alpha <= 0 {
		return
	}
	pixel := &p.pixels[y*OceanWidth+x]
	for channel := 0; channel < 3; channel++ {
		dest := float64(pixel[channel])
		pixel[channel] = uint8(math.RoundToEven(dest + (float64(color[channel])-dest)*alpha))
	}
}
func (p *colonyPicture) span(start, end float64, limit int) (int, int) {
	return int(math.Max(0, math.Floor(start))), int(math.Min(float64(limit), math.Ceil(end)))
}
func (p *colonyPicture) polygon(path []point, color RGB, alpha float64) {
	if len(path) < 3 {
		return
	}
	top, bottom := float64(OceanHeight), 0.0
	for _, q := range path {
		top = math.Min(top, q.Y)
		bottom = math.Max(bottom, q.Y)
	}
	y0, y1 := p.span(top, bottom, OceanHeight)
	for row := y0; row < y1; row++ {
		scan := float64(row) + 0.5
		var hits []float64
		prev := path[len(path)-1]
		for _, q := range path {
			if (prev.Y > scan) != (q.Y > scan) {
				hits = append(hits, prev.X+(q.X-prev.X)*((scan-prev.Y)/(q.Y-prev.Y)))
			}
			prev = q
		}
		for i := 1; i < len(hits); i++ {
			for j := i; j > 0 && hits[j] < hits[j-1]; j-- {
				hits[j], hits[j-1] = hits[j-1], hits[j]
			}
		}
		for i := 0; i+1 < len(hits); i += 2 {
			a, b := hits[i], hits[i+1]
			x0, x1 := p.span(a, b, OceanWidth)
			for col := x0; col < x1; col++ {
				p.dot(col, row, color, alpha*(math.Min(b, float64(col+1))-math.Max(a, float64(col))))
			}
		}
	}
}
func (p *colonyPicture) line(path []point, color RGB, stroke, alpha float64) {
	reach := stroke/2 + 0.7
	for i := 1; i < len(path); i++ {
		a, b := path[i-1], path[i]
		dx, dy := b.X-a.X, b.Y-a.Y
		square := dx*dx + dy*dy
		inv := 0.0
		if square > 0 {
			inv = 1 / square
		}
		x0, x1 := p.span(math.Min(a.X, b.X)-reach, math.Max(a.X, b.X)+reach, OceanWidth)
		y0, y1 := p.span(math.Min(a.Y, b.Y)-reach, math.Max(a.Y, b.Y)+reach, OceanHeight)
		for row := y0; row < y1; row++ {
			py := float64(row) + 0.5 - a.Y
			for col := x0; col < x1; col++ {
				px := float64(col) + 0.5 - a.X
				at := math.Max(0, math.Min(1, (px*dx+py*dy)*inv))
				dist2 := math.Pow(px-at*dx, 2) + math.Pow(py-at*dy, 2)
				if dist2 < reach*reach {
					p.dot(col, row, color, alpha*math.Min(reach-math.Sqrt(dist2), 1))
				}
			}
		}
	}
}
func (p *colonyPicture) ellipse(center, radii point, angle float64, color RGB, alpha float64) {
	sin, cos := math.Sincos(angle)
	wide := math.Hypot(cos*radii.X, sin*radii.Y) + 1
	tall := math.Hypot(sin*radii.X, cos*radii.Y) + 1
	edge := math.Min(radii.X, radii.Y)
	x0, x1 := p.span(center.X-wide, center.X+wide, OceanWidth)
	y0, y1 := p.span(center.Y-tall, center.Y+tall, OceanHeight)
	for row := y0; row < y1; row++ {
		dy := float64(row) + 0.5 - center.Y
		for col := x0; col < x1; col++ {
			dx := float64(col) + 0.5 - center.X
			u := (dx*cos + dy*sin) / radii.X
			v := (dy*cos - dx*sin) / radii.Y
			distance := math.Hypot(u, v)
			p.dot(col, row, color, alpha*math.Min(0.65+(1-distance)*edge, 1))
		}
	}
}
func (p *colonyPicture) glow(center point, rx, ry float64, color RGB, alpha float64) {
	x0, x1 := p.span(center.X-2*rx, center.X+2*rx, OceanWidth)
	y0, y1 := p.span(center.Y-2*ry, center.Y+2*ry, OceanHeight)
	weights := make([]float64, x1-x0)
	for col := x0; col < x1; col++ {
		q := (float64(col) + 0.5 - center.X) / rx
		weights[col-x0] = math.Exp(-q * q)
	}
	for row := y0; row < y1; row++ {
		q := (float64(row) + 0.5 - center.Y) / ry
		vertical := alpha * math.Exp(-q*q)
		for col := x0; col < x1; col++ {
			p.dot(col, row, color, vertical*weights[col-x0])
		}
	}
}
func (p *colonyPicture) jewel(center point, radius float64, color RGB, alpha float64) {
	p.ellipse(center, point{radius * 4.0 / 3, radius}, 0, color, alpha)
}
func (p *colonyPicture) shine(center point, radius float64, color RGB, alpha float64) {
	p.glow(center, radius*4.0/3, radius, color, alpha)
}

func colonyEase(t float64) float64 { t = math.Max(0, math.Min(1, t)); return t * t * (3 - 2*t) }
func colonyWave(t float64) float64 { return math.Sin(2 * math.Pi * t / 9) }

type colonyPosture func(s, off float64) point

func newColonyPosture(t float64) colonyPosture {
	const start, end, pivot = -8, 124, 34
	path := make([]point, end-start+1)
	run := 0.0
	for _, stroke := range [][3]float64{{0.55, 0.48, -1}, {1.37, 0.96, 0.15}, {2.18, 0.79, 0.2}, {3.01, 0.45, 1}, {4.87, 0.54, 1}, {5.72, 1, -0.12}, {6.63, 0.84, -0.35}, {7.57, 0.45, -0.7}} {
		age := t - stroke[0]
		run += stroke[1] * (0.56*colonyEase(age/0.61) + 0.44*colonyEase(age/1.38) - t/9)
	}
	path[pivot-start] = point{259/(4.0/3) + 8.9*run + 2.6*colonyWave(t-1), 55 - 10.8*run + 1.3*colonyWave(t+1)}
	heading := func(s float64) float64 {
		soft := math.Max((s-66)/49, 0)
		lag := s*0.009 + 1.2*soft
		return 0.635 + 0.139*colonyWave(t-lag-1.6) + 0.032*colonyWave(2*(t-lag)-0.6) + 0.083*math.Sin(s*0.057-0.56) + soft*(0.39*colonyWave(2*t-10*soft)+0.22*math.Sin(5*soft+0.9))
	}
	for _, step := range []int{1, -1} {
		sign := float64(step)
		s := pivot + step
		for s >= start && s <= end {
			x, y := path[s-step-start].X, path[s-step-start].Y
			sin, cos := math.Sincos(heading(float64(s) - sign/2))
			path[s-start] = point{x - sign*sin, y + sign*cos}
			s += step
		}
	}
	return func(s, off float64) point {
		i := int(math.Floor(s)) - start
		f := s - math.Floor(s)
		sin, cos := math.Sincos(heading(s))
		x, y := path[i].X, path[i].Y
		u, v := path[i+1].X, path[i+1].Y
		return point{(4.0 / 3) * (x + (u-x)*f + off*cos), y + (v-y)*f + off*sin}
	}
}

type colonyGlint struct {
	center point
	arc    []point
	alpha  float64
}

func colonyBell(p *colonyPicture, along colonyPosture, t, side float64, rank int, light float64) colonyGlint {
	pairs := [][3]float64{{0, -2, 0.61}, {7, 3, 0.71}, {17, 11.8, 0.82}, {29, 22.8, 0.94}, {44.5, 36.2, 1.01}, {64, 54, 1.07}}
	back, front, size := pairs[rank][0], pairs[rank][1], pairs[rank][2]
	far := side < 0
	s := front
	if far {
		s = back
	}
	i := float64(rank)
	refill := 0.37 + 0.018*i + 0.025*side
	squeeze := 0.0
	for _, stroke := range [][3]float64{{0.55, 0.48, -1}, {1.37, 0.96, 0.15}, {2.18, 0.79, 0.2}, {3.01, 0.45, 1}, {4.87, 0.54, 1}, {5.72, 1, -0.12}, {6.63, 0.84, -0.35}, {7.57, 0.45, -0.7}} {
		age := t - stroke[0] - 0.033*i - 0.042*stroke[2]*side
		pinch := colonyEase(age/0.26) * (1 - colonyEase((age-0.29)/refill))
		squeeze += pinch * stroke[1] * (1 - 0.48*math.Max(side*stroke[2], 0))
	}
	rocking := colonyWave(t + 0.34 - i*0.33)
	shine := light
	if far {
		shine *= 0.91
	}
	shine *= 0.90 + 0.1*colonyWave(t+0.8*i)
	breadth := 1.08 + 0.045*rocking*side
	if far {
		breadth = 1.15 + 0.045*rocking*side
	}
	project := func(x, y, neck, taper float64) point {
		depth := colonyEase(y / 17)
		axis := 4.4 + 0.35*y
		pinch := squeeze * (neck + taper*depth)
		off := x - (x-axis)*pinch - depth*(0.82*squeeze+0.38*rocking*side)
		return along(s+size*(y+0.62*depth*squeeze), side*size*breadth*off)
	}
	pp := func(x, y float64) point { return project(x, y, 0.08, 0.28) }
	qq := func(x, y float64) point { return project(x, y, 0.47, 0.14) }
	hull := []point{pp(.1, 1.1), pp(2.6, -.3), pp(5.5, -.75), pp(9.4, .15), pp(13.2, 2.7), pp(15.6, 6.6), pp(16.6, 10.1), pp(16.6, 14), pp(15.9, 17.4), pp(16.6, 18.9), pp(15.6, 20.5), pp(12.8, 22.2), pp(9.9, 23), pp(6.4, 20.4), pp(4.2, 16.7), pp(1.9, 11), pp(.6, 5.4), pp(.1, 1.1)}
	upper := hull[:10]
	base := hull[9:13]
	inner := make([]point, 6)
	for j := 0; j < 6; j++ {
		inner[j] = hull[17-j]
	}
	rib := []point{pp(1.4, 1.1), pp(4.7, 1.3), pp(7.1, 4.3), pp(9, 8.6), pp(10.6, 14), pp(12.2, 18.8), pp(13.4, 21.8)}
	well := []point{qq(10.2, 22.5), qq(7.1, 19.7), qq(4.6, 14.6), qq(3.4, 10), qq(3.8, 6.6), qq(5.5, 4.3), qq(7.2, 4.1), qq(10.6, 5.7), qq(13.6, 10), qq(14.4, 15.7), qq(15.2, 19.4)}
	shoulder := append([]point{}, upper...)
	for i := len(rib) - 1; i >= 0; i-- {
		shoulder = append(shoulder, rib[i])
	}
	glass := RGB{41, 142, 147}
	if far {
		glass = RGB{48, 112, 158}
	}
	p.glow(pp(7, 7), 10*size, 8*size, RGB{65, 158, 161}, shine*.14)
	p.polygon(hull, glass, shine*.53)
	p.polygon(shoulder, RGB{78, 178, 167}, shine*.29)
	p.polygon(well, RGB{8, 29, 50}, shine*(.71+.16*squeeze))
	p.line(well[:7], RGB{104, 148, 209}, .62, shine*.55)
	p.line(well[6:], RGB{65, 158, 161}, .58, shine*.61)
	rc := RGB{123, 220, 190}
	if far {
		rc = RGB{104, 148, 209}
	}
	p.line(rib[1:6], rc, .53, shine*(.27+.19*squeeze))
	p.line(inner, RGB{65, 158, 161}, .74, shine*.48)
	uc := RGB{123, 220, 190}
	if far {
		uc = RGB{129, 208, 215}
	}
	p.line(upper, uc, 1.15, shine*.95)
	p.line(upper[3:6], RGB{192, 251, 224}, .97, shine*(.57+.34*colonyWave(t+i+side)))
	p.line([]point{pp(6.1, 1.5), pp(9.3, 2), pp(12.2, 4.5), pp(14.5, 8.3)}, RGB{192, 251, 224}, .46, shine*.34)
	p.line(base, RGB{6, 24, 40}, 2.36, shine*.86)
	p.line(base, RGB{123, 220, 190}, .73, shine*.75)
	p.line([]point{pp(10.1, 20.5), pp(12.2, 20), pp(14.8, 18.3), pp(15.6, 17.2)}, RGB{65, 158, 161}, .57, shine*.79)
	p.line([]point{pp(4.4, 11), pp(5.8, 15.8), pp(8.4, 19)}, RGB{192, 251, 224}, .44, shine*.31)
	p.line([]point{pp(11.8, 22.5), pp(14.2, 21.7)}, RGB{192, 251, 224}, .54, shine*(.52+.42*squeeze))
	sun := colonyWave(2*t - 1.16*i + side*1.2)
	spec := .5 + .5*sun
	p.glow(pp(10, 11), 5.1, 3.7, RGB{118, 144, 217}, .17*shine*spec)
	p.line([]point{pp(8.3+.6*sun, 8.4+2.1*sun), pp(9.3+.6*sun, 10+2.1*sun)}, RGB{170, 207, 255}, .83, shine*(.16+.83*spec))
	p.ellipse(pp(11.4, 12+sun), point{.84, .62}, 0, RGB{192, 251, 224}, shine*(.19+.54*spec))
	dim := (rank+map[bool]int{true: 0, false: 1}[far])%3 == 1
	alpha := (.70 + .26*spec + .04*squeeze)
	if dim {
		alpha *= .28
	}
	return colonyGlint{pp(9.4, .25), []point{pp(7.4, -.31), pp(9.4, .15), pp(11.5, 1.51)}, alpha}
}
func colonyTrailing(p *colonyPicture, along colonyPosture, t, light float64) {
	thread := make([]point, 20)
	for j := range thread {
		i := float64(j)
		s := 67 + i*2.52
		tip := i / 19
		curl := .54 * math.Sin(.77*i+1.42*colonyWave(t))
		thread[j] = along(s, .42*curl)
		for _, v := range []struct {
			dir  float64
			col  RGB
			tuft int
		}{{-1, RGB{123, 220, 190}, 5}, {1, RGB{104, 148, 209}, 2}} {
			dir := v.dir
			swing := colonyWave(2*t - tip*5.25 + .38*dir)
			h := (.84 - .44*tip) * (1.08 + .36*math.Sin(i*4.2+dir))
			w := dir * (4.8 + 1.4*swing) * h
			fan := []point{thread[j], along(s+1.1, w*.65), along(s+3.6, w), along(s+5.7+swing, w*.57+curl)}
			p.polygon(fan, RGB{65, 158, 161}, .15*h*light)
			p.line(fan, v.col, .44, (.10+.28*h)*light)
			p.ellipse(fan[1], point{1.05 * h, .75 * h}, 0, RGB{192, 251, 224}, light*.74)
			if j%6 == v.tuft {
				tuft := []point{fan[1], along(s+3.8, w*1.21), along(s+6.6, w*1.36+swing), along(s+8.7, w*1.34+1.65*swing)}
				p.line(tuft, RGB{123, 220, 190}, .54, .45*light)
			}
		}
	}
	p.line(thread[:14], RGB{65, 158, 161}, 1.55, .35*light)
	p.line(thread, RGB{192, 251, 224}, .51, .47*light)
	for _, v := range [][3]float64{{65.2, 1.25, 1.32}, {69.8, -.7, 1.74}, {72.7, 1.6, .79}} {
		pt := along(v[0], v[1])
		r := v[2]
		p.glow(pt, r*3.7, r*2.9, RGB{255, 152, 57}, .30)
		p.ellipse(pt, point{r * 1.23, r * 1.26}, .58, RGB{255, 185, 101}, .98)
		p.ellipse(along(v[0]-.42, v[1]-.38), point{r * .76, r * .71}, 0, RGB{255, 232, 164}, .99)
		p.ellipse(along(v[0]-.65, v[1]-.5), point{.69, .61}, 0, RGB{244, 254, 223}, .92)
	}
}
func paintColony(canvas *oceanCanvas, t float64) {
	p := &colonyPicture{canvas.pixels}
	along := newColonyPosture(t)
	sun := colonyEase(t/1.32) * colonyEase((9-t)/1.27)
	light := .24 + .76*sun
	var far []colonyGlint
	for j := 0; j < 6; j++ {
		far = append(far, colonyBell(p, along, t, -1, 5-j, light))
	}
	stem := make([]point, 35)
	for j := range stem {
		stem[j] = along(2*float64(j), 0)
	}
	p.line(stem, RGB{65, 158, 161}, 2.2, .38*light)
	p.line(stem, RGB{192, 251, 224}, .74, .76*light)
	var near []colonyGlint
	for j := 0; j < 6; j++ {
		near = append(near, colonyBell(p, along, t, 1, 5-j, light))
	}
	for _, g := range append(far, near...) {
		p.glow(g.center, 5.8, 4.6, RGB{255, 158, 69}, g.alpha*.36)
		p.line(g.arc, RGB{255, 185, 101}, 1.17, g.alpha)
		p.ellipse(g.arc[1], point{1.04, .82}, 0, RGB{255, 232, 164}, g.alpha)
	}
	colonyTrailing(p, along, t, light)
	fl := []point{along(3, 0), along(.2, 0), along(-1.04, -1.7), along(-1.61, -4.1)}
	p.glow(fl[2], 8.8, 6.6, RGB{123, 220, 190}, .32*light)
	p.line(fl, RGB{123, 220, 190}, 2.05, light*.94)
	p.line(fl[1:], RGB{244, 254, 223}, 1.01, .92)
	p.ellipse(fl[2], point{1.88, 1.06}, .68, RGB{244, 254, 223}, .97)
}
