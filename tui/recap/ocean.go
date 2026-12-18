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
			{300, 24, 11}, {288, 43, 16}, {269, 55, 21}, {240, 74, 27}, {268, 99, 49},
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
		paintCurl(canvas, time)
	case SceneFarewell:
		paintRays(canvas, time)
	}

	seed := uint32(61317)
	random := func() float64 {
		seed = seed*1664525 + 1013904223
		return float64(seed) / float64(^uint32(0))
	}
	for i := 0; i < 138; i++ {
		depth := random()
		x := math.Mod(random()*320+time*(1+depth*5), 320)
		y := math.Mod(random()*144+time*depth*2, 144)
		canvas.glow(x, y, 0.7+depth, RGB{156, 207, 203}, 0.18+0.5*depth)
	}
	for y := 0; y < OceanHeight; y++ {
		for x := 0; x < OceanWidth; x++ {
			vignette := 0.2 + 0.8*math.Max(0, math.Min(1, (float64(x)-80)/330))
			pixel := &canvas.pixels[y*OceanWidth+x]
			for channel := 0; channel < 3; channel++ {
				pixel[channel] = uint8(float64(pixel[channel]) * vignette)
			}
		}
	}
	return canvas.pixels
}

func paintRays(canvas *oceanCanvas, time float64) {
	outline := []point{{0, 0}, {8, 0}, {15, 3}, {18, 12}, {34, 8}, {70, 2}, {88, 7}, {72, 16}, {38, 22}, {18, 19}, {12, 28}, {5, 30}, {0, 25}}
	for index, course := range []struct{ x, y, span, speed, tilt, phase float64 }{
		{205, 28, 18, 0.7, -0.85, 3.3},
		{282, 112, 26, 0.9, -0.8, 1.8},
		{256, 70, 62, 1.15, -0.95, -0.2},
	} {
		centerX := course.x + 6*course.speed*time
		centerY := course.y - 3*course.speed*time*0.4
		ink := RGB{11, 45, 60}
		if course.span > 40 {
			ink = RGB{5, 29, 43}
		} else if index == 1 {
			ink = RGB{4, 20, 32}
		}
		for _, hand := range []float64{-1, 1} {
			polygon := make([]point, len(outline))
			for i, vertex := range outline {
				bend := math.Sin(time*0.9 + course.phase - vertex.X*0.02)
				x := vertex.X * hand
				y := vertex.Y + 0.012*math.Abs(x)*bend
				polygon[i] = point{
					X: centerX + x*math.Cos(course.tilt) - y*math.Sin(course.tilt),
					Y: centerY + x*math.Sin(course.tilt) + y*math.Cos(course.tilt),
				}
			}
			canvas.fill(polygon, ink, 1)
			canvas.line(polygon, RGB{20, 79, 91}, 0.35)
			if course.span > 40 {
				lit := append([]point(nil), polygon...)
				for i := range lit {
					lit[i].X -= 3 * hand
					lit[i].Y += 4
				}
				canvas.fill(lit, RGB{68, 132, 139}, 0.38)
			}
		}
		tail := cubicBezier([]point{
			{centerX, centerY + 12},
			{centerX + 8, centerY + 52},
			{centerX - 10, centerY + 82},
			{centerX + 8*math.Sin(time*0.7+course.phase), centerY + 112},
		})
		canvas.line(tail, ink, 0.6)
	}
}

func paintJelly(canvas *oceanCanvas, x, y, radius, clock, light float64) {
	light *= light
	breathe := 0.5 + 0.5*math.Sin(clock*1.3)
	width := radius * (0.82 + 0.12*breathe)
	height := radius * (0.42 + 0.08*breathe)
	bell := make([]point, 0, 64)
	for i := 0; i <= 32; i++ {
		t := math.Pi * float64(i) / 32
		bell = append(bell, point{x + width*math.Cos(t), y - height*math.Sin(t)})
	}
	for i := 32; i >= 0; i-- {
		t := math.Pi * float64(i) / 32
		ripple := 0.91 + 0.09*math.Sin(9*t+clock*2)
		bell = append(bell, point{x + width*math.Cos(t)*ripple, y + height*0.22*math.Sin(t) + 0.12*height*math.Cos(7*t)})
	}
	canvas.glow(x, y, radius*1.15, RGB{234, 112, 55}, 0.14*light)
	canvas.fill(bell, RGB{242, 190, 132}, 0.31*light)
	canvas.line(bell, RGB{255, 228, 181}, 0.67*light)
	for strand := 0; strand < 7; strand++ {
		baseX := x + width*(float64(strand)-3)/4.3
		var path []point
		for step := 0; step <= 16; step++ {
			fraction := float64(step) / 16
			path = append(path, point{
				X: baseX + math.Sin(clock*1.1+float64(strand)*0.8+fraction*4)*radius*0.05*fraction,
				Y: y + height*0.25 + fraction*radius*(1.05+0.22*math.Cos(float64(strand)+clock)),
			})
		}
		canvas.line(path, RGB{255, 224, 169}, 0.22*light)
	}
	for ray := 0; ray < 4; ray++ {
		angle := (float64(ray) + 0.5) * math.Pi / 4
		canvas.line([]point{
			{x + width*0.72*math.Cos(angle), y + 2},
			{x + width*1.02*math.Cos(angle), y + height*0.23},
		}, RGB{255, 239, 190}, 0.28*light)
	}
}

func paintColony(canvas *oceanCanvas, time float64) {
	baseY := 112.0
	sway := math.Sin(time * 0.35)
	for cluster := 0; cluster < 7; cluster++ {
		center := 62 + float64(cluster)*36 + math.Sin(time*0.2+float64(cluster))*5
		height := 35 + 12*math.Sin(float64(cluster)*1.7+time*0.25)
		lift := 5*sway + float64(cluster)*2
		stem := cubicBezier([]point{
			{center, baseY},
			{center - 10, baseY - height*0.35},
			{center + 12, baseY - height*0.72},
			{center + lift, baseY - height},
		})
		canvas.line(stem, RGB{65, 158, 161}, 0.7)
		canvas.line(stem, RGB{192, 251, 224}, 0.24)
		for bud := 0; bud < 3; bud++ {
			fraction := 0.42 + float64(bud)*0.23
			index := int(fraction * float64(len(stem)-1))
			position := stem[index]
			radius := 4.5 + 2*math.Sin(float64(bud+cluster)+time*0.8)
			canvas.glow(position.X, position.Y, radius*2.3, RGB{255, 152, 57}, 0.26)
			canvas.fill(circlePolygon(position.X, position.Y, radius), RGB{255, 185, 101}, 0.83)
			canvas.glow(position.X-radius*0.25, position.Y-radius*0.25, radius*0.47, RGB{255, 232, 164}, 0.8)
		}
	}
}

func paintCurl(canvas *oceanCanvas, time float64) {
	for strand := 0; strand < 9; strand++ {
		baseX := 52 + float64(strand)*27
		phase := float64(strand)*0.81 + time*0.24
		path := make([]point, 0, 60)
		length := 65 + float64(strand%3)*18
		for step := 0; step < 60; step++ {
			fraction := float64(step) / 59
			curl := 4.0 * math.Pow(1+0.5*math.Sin(phase+float64(strand)), 2)
			angle := phase + fraction*curl + fraction*1.9
			radius := length * (1 - 0.58*fraction)
			path = append(path, point{
				X: baseX + radius*math.Cos(angle) + 6*math.Sin(time*0.6+float64(strand)),
				Y: 28 + radius*math.Sin(angle)*0.55 + fraction*78,
			})
		}
		canvas.line(path, RGB{112, 177, 207}, 0.34)
		canvas.line(path[:30], RGB{245, 130, 101}, 0.43)
		for bead := 8; bead < len(path); bead += 9 {
			position := path[bead]
			canvas.glow(position.X, position.Y, 5.5, RGB{255, 152, 57}, 0.24)
			canvas.fill(circlePolygon(position.X, position.Y, 2.4), RGB{255, 199, 103}, 0.8)
		}
	}
}

func circlePolygon(x, y, radius float64) []point {
	polygon := make([]point, 0, 16)
	for i := 0; i < 16; i++ {
		angle := 2 * math.Pi * float64(i) / 16
		polygon = append(polygon, point{x + radius*math.Cos(angle), y + radius*math.Sin(angle)})
	}
	return polygon
}
