package recap

import "math"

type point struct{ X, Y float64 }

type oceanCanvas struct {
	pixels []RGB
}

func newOceanCanvas() *oceanCanvas {
	return &oceanCanvas{pixels: make([]RGB, OceanWidth*OceanHeight)}
}

func (c *oceanCanvas) dot(x, y int, color RGB, alpha float64) {
	if x < 0 || y < 0 || x >= OceanWidth || y >= OceanHeight || alpha <= 0 {
		return
	}
	if alpha > 1 {
		alpha = 1
	}
	pixel := &c.pixels[y*OceanWidth+x]
	for channel := 0; channel < 3; channel++ {
		destination := float64(pixel[channel])
		pixel[channel] = uint8(destination + (float64(color[channel])-destination)*alpha)
	}
}

func (c *oceanCanvas) glow(x, y, radius float64, color RGB, alpha float64) {
	if radius <= 0 {
		return
	}
	left, right := int(math.Floor(x-radius)), int(math.Floor(x+radius))
	top, bottom := int(math.Floor(y-radius)), int(math.Floor(y+radius))
	for row := top; row <= bottom; row++ {
		for column := left; column <= right; column++ {
			dx, dy := float64(column)-x, float64(row)-y
			distance := (dx*dx + dy*dy) / (radius * radius)
			if distance < 1 {
				falloff := 1 - distance
				c.dot(column, row, color, alpha*falloff*falloff)
			}
		}
	}
}

func (c *oceanCanvas) line(path []point, color RGB, alpha float64) {
	for index := 1; index < len(path); index++ {
		start, end := path[index-1], path[index]
		dx, dy := end.X-start.X, end.Y-start.Y
		steps := int(math.Ceil(math.Max(math.Abs(dx), math.Abs(dy))))
		if steps < 1 {
			steps = 1
		}
		for step := 0; step < steps; step++ {
			t := float64(step) / float64(steps)
			c.glow(start.X+dx*t, start.Y+dy*t, 1.17, color, alpha)
		}
	}
}

func (c *oceanCanvas) fill(polygon []point, color RGB, alpha float64) {
	if len(polygon) < 3 {
		return
	}
	minY, maxY := float64(OceanHeight), 0.0
	for _, vertex := range polygon {
		minY = math.Min(minY, vertex.Y)
		maxY = math.Max(maxY, vertex.Y)
	}
	start := int(math.Max(0, math.Floor(minY)))
	end := int(math.Min(float64(OceanHeight-1), math.Ceil(maxY)))
	for y := start; y <= end; y++ {
		scan := float64(y) + 0.5
		crossings := make([]float64, 0, 8)
		previous := polygon[len(polygon)-1]
		for _, vertex := range polygon {
			if (previous.Y > scan) != (vertex.Y > scan) {
				t := (scan - previous.Y) / (vertex.Y - previous.Y)
				crossings = append(crossings, previous.X+(vertex.X-previous.X)*t)
			}
			previous = vertex
		}
		for left := 0; left+1 < len(crossings); left += 2 {
			a, b := crossings[left], crossings[left+1]
			if a > b {
				a, b = b, a
			}
			for x := int(math.Round(a)); x < int(math.Round(b)); x++ {
				c.dot(x, y, color, alpha)
			}
		}
	}
}

func cubicBezier(handles []point) []point {
	if len(handles) < 4 {
		return append([]point(nil), handles...)
	}
	path := []point{handles[0]}
	for offset := 0; offset+3 < len(handles); offset += 3 {
		control := handles[offset : offset+4]
		for step := 1; step <= 10; step++ {
			t := float64(step) / 10
			u := 1 - t
			weights := [4]float64{u * u * u, 3 * u * u * t, 3 * u * t * t, t * t * t}
			next := point{}
			for index, weight := range weights {
				next.X += control[index].X * weight
				next.Y += control[index].Y * weight
			}
			path = append(path, next)
		}
	}
	return path
}

func sizeForFrames(frame []RGB, width, height int) int {
	return len(frame)
}

// RenderOcean paints one deterministic frame. Scene controls the silhouettes;
// time advances the scene clock and progress moves the largest subject.
func RenderOcean(scene Scene, time, progress float64) []RGB {
	canvas := newOceanCanvas()
	sun := 1.0
	switch scene {
	case SceneColony, SceneCurl:
		sun = 0.27
	case SceneBells, SceneModel:
		sun = 0.13
	}
	for y := 0; y < OceanHeight; y++ {
		ambient := math.Exp(-float64(y) / 81)
		for x := 0; x < OceanWidth; x++ {
			u := (float64(x) - 188) / (73 + 1.14*float64(y))
			beamAngle := 21*u + 0.47*time + math.Sin(8*u-time*0.3)
			beam := math.Max(0, math.Cos(beamAngle))
			beam = math.Pow(beam, 5)
			wave := math.Sin(float64(x)*0.09 + float64(y)*0.68 + time*0.77 +
				1.4*math.Sin(float64(x)*0.046-float64(y)*0.2-time*0.35))
			center := math.Exp(-u * u * 0.9)
			light := sun * ambient * (0.44 + 0.56*center + beam*0.44 + math.Max(0, wave)*math.Exp(-float64(y)/12))
			canvas.pixels[y*OceanWidth+x] = RGB{
				uint8(3 + 44*light),
				uint8(13 + 113*light),
				uint8(26 + 93*light + ambient*13),
			}
		}
	}

	switch scene {
	case SceneRays:
		paintRays(canvas, time)
	case SceneBells:
		positions := [...][3]float64{
			{300, 24, 10}, {288, 43, 15}, {269, 55, 21}, {240, 74, 25}, {268, 99, 49},
		}
		for index, item := range positions {
			clock := time + float64(index)*1.44
			x := item[0] - 26*progress
			y := item[1] - 26*progress + 1.7*math.Sin(clock)
			paintJelly(canvas, x, y, item[2], clock, 0.27+0.18*float64(index))
		}
	case SceneModel:
		paintJelly(canvas, 237+4*math.Sin(time), 67-9*progress, 55, time, 1)
	case SceneColony:
		paintColony(canvas, time)
	case SceneCurl:
		paintCurlScene(canvas, time)
	case SceneFarewell, SceneOpening:
	}

	seed := uint32(61317)
	random := func() float64 {
		seed = seed*1664525 + 1013904223
		return float64(float32(seed) / float32(^uint32(0)))
	}
	for i := 0; i < 138; i++ {
		depth := random()
		x := math.Mod(random()*320+time*(1+depth*5), 320)
		y := math.Mod(random()*144+time*depth*2, 144)
		canvas.glow(x, y, 0.7+depth, RGB{156, 207, 203}, 0.18+0.5*depth)
	}
	for y := 0; y < OceanHeight; y++ {
		for x := 0; x < 190; x++ {
			vignette := 0.2 + 0.8*math.Max(0, math.Min(1, (float64(x*3)-240)/330))
			pixel := &canvas.pixels[y*OceanWidth+x]
			for channel := 0; channel < 3; channel++ {
				pixel[channel] = uint8(float64(pixel[channel]) * vignette)
			}
		}
	}
	return canvas.pixels
}

type mantaPose struct {
	center         point
	span           float64
	yawX, yawY     float64
	rollX, rollY   float64
	pitchX, pitchY float64
	phase          float64
}

func (p mantaPose) project(q point) point {
	r := math.Max(math.Abs(q.X)-17, 0)
	wave := math.Sin(p.phase - 0.0062*(r+q.Y))
	sweep := (0.055 + 0.0024*r) * wave * (1.24 - 0.24*wave*wave)
	s, c := math.Sincos(sweep)
	sign := 0.0
	if q.X > 0 {
		sign = 1
	} else if q.X < 0 {
		sign = -1
	}
	l := q.X + sign*r*(c-1)
	belly := r * s
	a := p.rollY*l - p.rollX*belly
	b := p.rollY*belly + p.rollX*l
	depth := b*p.pitchY - q.Y*p.pitchX
	aft := q.Y*p.pitchY + b*p.pitchX
	w := p.span / (100 - 0.163*depth)
	return point{
		X: p.center.X + w*(a*p.yawY-aft*p.yawX),
		Y: p.center.Y + w*0.75*(aft*p.yawY+a*p.yawX),
	}
}

func (p mantaPose) path(hand float64, shape []point) []point {
	out := make([]point, len(shape))
	for i, q := range shape {
		out[i] = p.project(point{X: q.X * hand, Y: q.Y})
	}
	return out
}

func paintRays(canvas *oceanCanvas, t float64) {
	rim := cubicBezier([]point{{0, -42}, {4, -42}, {8, -42}, {10, -45}, {13, -51}, {10, -62}, {15, -62}, {20, -61}, {16, -42}, {20, -37}, {36, -29}, {97, -6}, {100, 17}, {69, 6}, {40, 16}, {10, 42}, {10, 49}, {5, 53}, {0, 51}})
	plane := cubicBezier([]point{{0, -40}, {9, -40}, {15, -35}, {21, -34}, {48, -23}, {79, -7}, {93, 11}, {47, -2}, {19, 21}, {0, 44}})
	stripe := cubicBezier([]point{{12, -32}, {38, -23}, {71, -8}, {80, 4}, {47, -11}, {23, -13}, {17, 11}, {20, -18}, {25, -20}, {12, -32}})
	for _, course := range []struct{ x, y, size, speed, heading, roll, offset float64 }{
		{201, 26, 15, 0.57, -53, 2, 3.35},
		{272, 121, 21, 0.82, -52, -3, 1.8},
		{261, 71, 65, 1.16, -54, -5, -0.25},
	} {
		near := course.size > 40
		phase := t*0.99 + course.offset
		heading := course.heading * math.Pi / 180
		yawX, yawY := math.Sincos(heading)
		roll := course.roll * math.Pi / 180
		rollX, rollY := math.Sincos(roll)
		pitchX, pitchY := math.Sincos(0.51)
		p := mantaPose{
			center: point{course.x + 3.2*course.speed*yawX*t, course.y - 2.4*course.speed*yawY*t},
			span:   course.size, yawX: yawX, yawY: yawY, rollX: rollX, rollY: rollY, pitchX: pitchX, pitchY: pitchY, phase: phase,
		}
		ink := RGB{16, 53, 65}
		if near {
			ink = RGB{5, 29, 43}
		} else if course.y > 70 {
			ink = RGB{4, 20, 32}
		}
		tail := cubicBezier([]point{{0, 41}, {1, 76}, {-4, 100}, {3 + 4*math.Sin(0.74*t+course.offset-1.2), 122}})
		tailInk := ink
		if near {
			tailInk = RGB{3, 17, 30}
		}
		canvas.line(p.path(1, tail), tailInk, 1)
		for _, hand := range []float64{-1, 1} {
			silhouette := p.path(hand, rim)
			canvas.fill(silhouette, ink, 1)
			canvas.line(silhouette, ink, 0.85)
			if !near {
				continue
			}
			lit := 0.79 - 0.046*hand - 0.032*math.Sin(phase-0.57)
			canvas.fill(p.path(hand, plane), RGB{68, 132, 139}, lit)
			canvas.fill(p.path(hand, stripe), RGB{102, 173, 169}, 0.56*lit)
			canvas.line(silhouette[25:39], RGB{98, 162, 165}, 0.74*lit)
			canvas.line(p.path(hand, []point{{14, -59}, {13, -48}, {10, -43}, {14.5, -47}, {15.5, -58}}), RGB{126, 188, 177}, lit)
			for i := 0; i < 5; i++ {
				k := float64(i)
				q := -23 + 5.9*k
				canvas.line(p.path(hand, []point{{9 - 0.7*k, q}, {15 - 0.8*k, q - 0.7}, {21 - 1.14*k, q + 1}}), ink, 0.61)
			}
		}
		if near {
			for _, m := range [][3]float64{{-1, -6, 4}, {-3, -12, 1.9}, {1, -17, 1.7}, {4, 10, 3}, {-2, 14, 3}, {-10, 16, 1.7}, {-22, 8, 4.2}, {-33, 4, 2}, {-41, 0, 3}, {-47, 4, 1.8}, {19, 11, 2}, {25, 5, 4}, {33, 6, 1.9}, {39, 1, 3}, {45, 0, 2}} {
				x, y, r := m[0], m[1], m[2]
				canvas.fill(p.path(1, []point{{x - r, y}, {x - 0.35*r, y - r}, {x + r, y - 0.6*r}, {x + 0.7*r, y + r}, {x - 0.6*r, y + 0.9*r}}), ink, 1)
			}
		}
	}
}

var (
	jellySilk  = RGB{255, 228, 181}
	jellyHoney = RGB{255, 171, 68}
	jellyPearl = RGB{192, 225, 207}
)

func jellyEase(t float64) float64 {
	a := math.Max(0, math.Min(1, t))
	return a * a * (3 - 2*a)
}

func jellyBeat(t, start, peak, end float64) float64 {
	d := math.Mod(t-start, 6)
	if d < 0 {
		d += 6
	}
	return jellyEase(d/(peak-start)) * (1 - jellyEase((d-peak+start)/(end-peak)))
}

func paintJelly(canvas *oceanCanvas, x, y, r, clock, light float64) {
	light *= light
	t := clock + 0.09*math.Sin(clock*0.92)
	crown := jellyBeat(t, 0.76, 2.12, 5.32)
	tuck := jellyBeat(t, 1.85, 314.0/100.0, 5.98)
	flare := jellyBeat(t, 0.92, 1.82, 2.87)
	h := 0.324 + 0.205*crown
	w := 0.96 - 0.315*tuck + 0.028*flare
	drop := 0.203*tuck - 0.041*flare
	depth := 0.146 - 0.031*tuck
	tilt := 0.148 + 0.058*math.Sin(0.68*clock+0.54)
	rise := 0.024 * jellyBeat(t, 1.47, 3.42, 6.70)
	p := func(u, v float64) point {
		return point{X: x + r*(u+tilt*v), Y: y + r*(v-0.563*tilt*u-rise)}
	}
	side := func(sideValue float64) []point {
		return cubicBezier([]point{
			p(0, -h),
			p(sideValue*(0.415-0.119*tuck), -h),
			p(sideValue*(0.55-0.045*tuck), -h+0.046+0.101*flare+0.065*tuck+0.012*sideValue*crown),
			p(sideValue*(0.75-0.197*tuck-0.09*flare), -0.213-0.026*crown+0.023*sideValue*crown),
			p(sideValue*(0.99-0.304*tuck-0.239*flare), -0.178+0.132*flare),
			p(sideValue*(1.01-0.29*tuck+0.02*flare), -0.09+0.169*tuck+0.118*flare),
			p(sideValue*w, drop),
		})
	}
	rim := func(a float64) point {
		near, across := math.Sincos(a)
		return p(w*across, drop+near*(depth+0.021*math.Sin(16*a)+0.009*math.Cos(32*a)))
	}
	close := r > 30
	left := side(-1)
	for i, j := 0, len(left)-1; i < j; i, j = i+1, j-1 {
		left[i], left[j] = left[j], left[i]
	}
	shell := append(left, side(1)...)
	path := func(sign float64) []point {
		result := make([]point, 65)
		result[0] = p(w, drop)
		result[64] = p(-w, drop)
		for i := 1; i < 64; i++ {
			result[i] = rim(sign * math.Pi * float64(i) / 64)
		}
		return result
	}
	lip, tail := path(1), path(-1)
	if close {
		for _, q := range shell[1:40] {
			canvas.glow(q.X, q.Y, 5.2, RGB{3, 15, 27}, 0.78)
		}
	}
	canvas.glow(p(0, -0.045).X, p(0, -0.045).Y, r*1.09, RGB{234, 112, 55}, 0.124*light)
	canvas.line(tail, jellyPearl, 0.36*light)
	curtain := func(front bool) {
		groups, count := 4, 1
		if close {
			groups, count = 8, 3
		}
		for k := 0; k < groups; k++ {
			a := (float64(k) + 0.6) * (math.Pi / float64(groups))
			if !front {
				a = -a
			}
			near, across := math.Sincos(a)
			for j := 0; j < count; j++ {
				seed := a*5.77 + float64(j)*2.57
				length := 1.92 + 0.38*math.Cos(seed)
				root := across*0.91 + 0.024*math.Sin(seed)
				slack := 0.12 + 0.88*jellyEase(-2.96*across-1.83)
				thread := make([]point, 57)
				for i := range thread {
					z := float64(i) / 56 * length
					d := t - (0.75+0.09*math.Sin(seed))*z
					tight := jellyBeat(d, 1.85, 3.14, 5.98)
					open := jellyBeat(d, 0.92, 1.82, 2.87)
					bend := jellyEase(z * 3.5)
					roll := jellyBeat(d+0.126*math.Sin(seed), 2.06, 2.91, 4.19) * bend * slack * (1 - 0.84*jellyEase(z-0.31))
					curl := seed*0.19 + 11.7*z - clock*2.094 + 1.02
					drift := z*(0.074+0.067*math.Sin(clock*0.89-z*2.1+seed)) + 0.097*z*math.Sin(0.91*clock-3.5*z+across)
					wave := 0.045 * math.Sin(clock*1.07-5.7*z+seed) * bend
					u := root*(0.96-0.315*tight+0.028*open)*(1-0.49*math.Min(z, 1.4)) + drift + wave + roll*(0.153*across+0.132*math.Cos(curl))
					v := z + 0.203*tight - 0.041*open + near*0.11 - 0.030 + roll*0.178*math.Sin(curl)
					thread[i] = p(u, v)
				}
				power := 0.143
				color := jellyPearl
				if front {
					power, color = 0.383, jellySilk
				}
				power *= light * (1 - 0.23*float64(j)) * (0.68 + 0.32*math.Abs(across))
				canvas.line(thread[:24], color, power)
				canvas.line(thread[23:42], color, power*0.66)
				canvas.line(thread[41:], color, power*0.34)
			}
		}
	}
	curtain(false)
	crownLen := len(shell)
	shellAll := append(append([]point{}, shell...), tail...)
	canvas.fill(shellAll, RGB{233, 165, 113}, 0.22*light)
	for _, k := range []int{0, 3, 2, 1} {
		f := float64(k)
		root := (f - 1.5) * 0.185
		length := []float64{0.89, 1.14, 0.99, 0.85}[k]
		var folds, border []point
		for i := 0; i <= 34; i++ {
			z := float64(i) / 34
			sweep := jellyBeat(t-0.8*z, 1.45, 2.70, 5.70)
			turn := 0.96*clock + 2.37*f - 13.1*z
			fan := 1.08 + 0.3*math.Sin(math.Pi*z) - 0.58*z - 0.19*sweep
			u := root*fan + 0.072*z*z + 0.065*z*math.Cos(0.71*clock+f-4*z) + 0.054*math.Sin(turn)
			v := length*z - 0.16 - 0.031*crown + 0.029*math.Cos(2*turn)
			size := (0.109 + 0.029*math.Cos(2.9*turn+f) + 0.029*math.Sin(turn+1.7)) * (1 - jellyEase((z-0.62)/0.38))
			folds = append(folds, p(u-size, v+0.032*math.Cos(turn)))
			border = append(border, p(u+size, v-0.029*math.Cos(turn)))
		}
		for i := len(border) - 1; i >= 0; i-- {
			folds = append(folds, border[i])
		}
		near := k == 1 || k == 2
		ll := light
		if !close {
			ll *= 0.59
		}
		color := RGB{212, 126, 58}
		if near {
			color = jellyHoney
		}
		alpha := 0.36 * ll
		if near {
			alpha = 0.53 * ll
		}
		canvas.fill(folds, color, alpha)
		lineColor := jellyHoney
		if near {
			lineColor = jellySilk
		}
		lineAlpha := 0.53 * ll
		if near {
			lineAlpha = 0.64 * ll
		}
		canvas.line(folds, lineColor, lineAlpha)
	}
	coreY := -0.110 - 0.095*crown + 0.038*tuck
	canvas.glow(p(0, coreY).X, p(0, coreY).Y, r*0.465, jellyHoney, 0.45*light)
	for _, k := range []int{2, 0, 3, 1} {
		f := float64(k)
		cx := (f - 1.5) * (0.188 - 0.034*crown)
		cy := coreY + 0.044*math.Sin(f*4.7) + 0.036*math.Abs(cx)
		rx := 0.202 - 0.031*crown
		ry := 0.102 + 0.052*crown
		mass := make([]point, 33)
		for i := range mass {
			a := math.Pi * float64(i) / 16
			b := 1 + 0.09*math.Sin(4*a+f) + 0.056*math.Sin(9*a-f)
			mass[i] = p(cx+rx*b*math.Cos(a), cy+ry*b*math.Sin(a))
		}
		canvas.fill(mass, RGB{255, 157, 38}, 0.79*light)
		canvas.line(mass[16:], jellySilk, 0.58*light)
		q := p(cx-0.035, cy-0.036)
		canvas.glow(q.X, q.Y, r*0.138, RGB{255, 232, 126}, 0.73*light)
	}
	curtain(true)
	shell = append(shell, lip...)
	canvas.fill(shell, RGB{250, 214, 171}, 0.171*light)
	canvas.line(shell, jellySilk, 0.8*light)
	_ = crownLen
	if close {
		for k := 0; k < 8; k++ {
			a := (float64(k) + 0.59) * math.Pi / 8
			q := math.Cos(a)
			channel := cubicBezier([]point{p(q*0.408, -h+0.101), p(q*0.74, -h+0.174), p(q*w*1.12, drop+0.015), rim(a)})
			canvas.line(channel, jellySilk, 0.33*light)
		}
	}
	canvas.line(lip, jellySilk, 0.43*light)
	canvas.line(shell[6:28], jellyPearl, 0.91*light)
	if close {
		for i := 0; i < 8; i++ {
			a := math.Pi * (float64(i) + 0.25) / 8
			glint := 0.48 + 0.26*math.Sin(a+0.46)
			q := rim(a)
			canvas.glow(q.X, q.Y, 2.56, jellySilk, light*glint)
		}
		for _, q := range shell[3:11] {
			canvas.glow(q.X+0.82, q.Y, 2.3, jellyPearl, 0.51*light)
		}
	}
	for _, q := range shell[4:28] {
		radius := 1.36
		if close {
			radius = 2.57
		}
		canvas.glow(q.X, q.Y, radius, RGB{255, 225, 169}, 0.265*light)
	}
}
