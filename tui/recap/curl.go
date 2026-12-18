package recap

import "math"

const curlAspect = 4.0 / 3.0

var (
	curlGlint = RGB{224, 255, 233}
	curlRim   = RGB{139, 244, 217}
	curlIris  = RGB{112, 177, 207}
	curlGold  = RGB{255, 199, 103}
	curlCream = RGB{255, 235, 158}
	curlCoral = RGB{254, 114, 65}
	curlBlood = RGB{183, 54, 53}
	curlRose  = RGB{245, 130, 101}
)

func curlMod(value, modulus float64) float64 {
	r := math.Mod(value, modulus)
	if r < 0 {
		r += modulus
	}
	return r
}

func curlPulse(time, i, side float64) float64 {
	delay := 0.097*i + 0.031*math.Sin(2.2*i) + 0.079*side
	squeeze := 0.0
	for _, s := range [][3]float64{{2.53, 1, 0.57}, {3.21, 0.69, 0.78}, {6.21, 0.86, 0.91}, {6.95, 1, 0.58}, {7.72, 0.58, 0.63}} {
		t := curlMod(time-s[0]-delay*s[2]+9, 9)
		squeeze += s[1] * colonyEase(t/0.19) * (1 - colonyEase((t-0.20)/0.48))
	}
	if i < 2 {
		t := time - 0.14 - 0.108*i
		if side < 0 {
			t = time - 4.93 - 0.108*i
		}
		squeeze += 0.89 * colonyEase(t/0.14) * (1 - colonyEase((t-0.16)/0.32))
		squeeze += 0.63 * colonyEase((t-0.39)/0.17) * (1 - colonyEase((t-0.58)/0.36))
	}
	return math.Min(squeeze, 1)
}

func curlDrift(time float64) float64 {
	t := curlMod(time+9, 9)
	return 9.2*colonyEase((t-2.58)/1.62) + 12.6*colonyEase((t-6.36)/2.09) - 21.8*t/9 + 3.7
}

func curlPitch(t float64) float64 {
	return -0.397 - 0.161*math.Cos(t-0.33) - 0.107*math.Cos(2*t-4.94)
}

type curlStem struct {
	pt    point
	angle float64
}
type curlPose struct {
	phase float64
	stem  [101]curlStem
}

func newCurlPose(time float64) curlPose {
	w := (time + 0.04) * 2 * math.Pi / 9
	x := 187.9 + curlDrift(time-0.19)
	y := 71 - 0.41*curlDrift(time-0.28) + 2.1*math.Sin(w-0.52)
	var stem [101]curlStem
	for i := range stem {
		stem[i] = curlStem{point{x, y}, curlPitch(w - 0.24)}
	}
	for i := 1; i < 101; i++ {
		k := (float64(i) - 0.5) / 100
		t := w - 1.1*k
		start := 0.25 + 0.031*math.Sin(t+0.51)
		turn := math.Max((k-start)/(1-start), 0)
		blend := math.Min(k/start, 1)
		curl := curlPitch(t-0.24)*(1-blend) + (0.25+0.094*math.Sin(t+0.04))*blend + (3.71+0.71*math.Cos(t-0.78))*math.Pow(turn, 1.19) + 0.062*math.Sin(4*t-k*7)*math.Sin(math.Pi*k)
		open := math.Pow(0.5+0.5*math.Cos(w-0.46*k-4.04), 2)
		sweep := 0.34*colonyEase((k-0.25)/0.29) - 2.3*colonyEase((k-0.77)/0.23)
		angle := curl + open*sweep
		ds := 0.954 * (1 - 0.089*open*colonyEase((k-0.48)/0.4))
		x -= ds * math.Cos(angle)
		y -= ds * math.Sin(angle)
		stem[i] = curlStem{point{x, y}, angle}
	}
	return curlPose{w, stem}
}

func (p curlPose) back(k int, offset, along float64) point {
	stem := p.stem[k]
	s, c := math.Sincos(stem.angle)
	return point{curlAspect * (stem.pt.X + s*offset - c*along), stem.pt.Y - c*offset - s*along}
}

func (p curlPose) head(distance, surface float64) point {
	w := p.phase
	stem := p.stem[0].pt
	k := distance / 46
	yaw := math.Pow(0.5+0.5*math.Cos(w+0.38*k-3.81), 4)
	a := curlPitch(w-0.26+0.52*k) + 0.14*yaw*(k-0.45)
	b := a + 0.15*yaw*k
	length := distance * (1 - 0.19*yaw - 0.026*math.Sin(w+0.51))
	u := length*math.Cos(a) + surface*math.Sin(b)
	v := length*math.Sin(a) - surface*math.Cos(b)
	return point{curlAspect * (stem.X + u), stem.Y + v}
}

func curlBell(p *colonyPicture, pose curlPose, time, side, i float64) {
	w := pose.phase
	size := 1.04 - 0.45*math.Exp(-i*0.57)
	press := curlPulse(time, i, side)
	roll := side * math.Sin(w+0.12*i-0.67)
	spot := 39 - 4.5*i - 0.237*i*i + side*(0.86+0.15*i)
	reach := side * (10.65*size - 1.97*press) * (1 + 0.068*roll)
	if side < 0 {
		reach *= 0.86
	}
	breadth := (5.1 + 0.39*i) * (1 - 0.122*press)
	lit := 0.5 + 0.5*math.Cos(2*w+i*0.86+side*0.7)
	power := 0.56 + 0.148*lit
	if side > 0 {
		power = 0.81 + 0.148*lit
	}
	pnt := func(a, b float64) point {
		return pose.head(spot+(a-0.22*b+0.068*roll*b)*breadth, reach*b)
	}
	skin := []point{pnt(-0.42, 0.01), pnt(0.28, 0.022), pnt(0.47, 0.13), pnt(0.52, 0.38), pnt(0.39, 0.73), pnt(0.25, 0.95), pnt(0.02, 1), pnt(-0.39, 0.93), pnt(-0.6, 0.77), pnt(-0.69, 0.45), pnt(-0.59, 0.15)}
	p.polygon(skin, RGB{67, 158, 168}, 0.30*power)
	shadow := []point{pnt(-0.48, 0.08), pnt(0.15, 0.03), pnt(-0.14, 0.24), pnt(-0.35, 0.58), pnt(-0.52, 0.59)}
	p.polygon(shadow, RGB{44, 92, 123}, 0.44)
	p.line(skin[7:], curlIris, 0.55, 0.38*power)
	p.line(skin[:6], curlRim, 0.63, 0.57*power)
	shoulder := []point{pnt(0.15, 0.1), pnt(0.46, 0.19), pnt(0.48, 0.56), pnt(0.28, 0.87), pnt(0.24, 0.47)}
	p.polygon(shoulder, curlRim, 0.17*power)
	p.line([]point{pnt(0.06, 0.09), pnt(0.16, 0.23), pnt(0.19, 0.47), pnt(0.02, 0.79)}, curlIris, 0.36, 0.5*power)
	p.line([]point{pnt(-0.13, 0), pnt(-0.35, 0.24), pnt(-0.41, 0.41), pnt(-0.23, 0.73)}, curlRose, 0.43, 0.49*power)
	p.line([]point{pnt(0.43, 0.26), pnt(0.43, 0.43), pnt(0.36, 0.67)}, curlGlint, 0.79, (0.28+0.71*lit)*power)
	sparkle := math.Pow(0.5+0.5*math.Cos(w*2+i*1.66+side*2.4), 2)
	p.jewel(pnt(-0.14, 0.47), 0.77, curlGlint, 0.78*sparkle)
	p.shine(pnt(0.26, 0.43), 2.6, curlRim, 0.13*lit*power)
	opening := 1 - press*0.62
	lip := make([]point, 11)
	for k := 0; k < 11; k++ {
		s, c := math.Sincos(float64(k) / 10 * 2 * math.Pi)
		lip[k] = pnt(-0.10+opening*(0.41*c-0.07*s), 0.838+0.085*opening*c+opening*0.19*s)
	}
	p.polygon(lip, RGB{7, 25, 47}, 0.77)
	p.line(lip[5:], curlRose, 0.47, 0.55*power)
	p.line(lip[:6], curlCoral, 0.8, 0.82*power)
	p.line(lip[1:4], curlGold, 0.59, (0.29+0.56*lit)*power)
	p.jewel(lip[1], 0.47+0.2*lit, curlCream, power*(0.55+0.26*lit))
	p.shine(lip[2], 2.4, curlGold, 0.115*power*(0.5+lit))
	p.jewel(pnt(0.14, 0.35), 0.43, curlGlint, 0.58*lit*power)
}

func curlTentacles(p *colonyPicture, pose curlPose) {
	w := pose.phase
	strands := [][4]float64{{4, 24, -2, 0.49}, {10, 39, 2, 0.97}, {15, 23, 1, 0.47}, {21, 48, 3, 0.76}, {26, 31, 4, 0.95}, {31, 37, 6, 0.53}, {35, 45, 7, 0.74}, {39, 26, 8, 0.69}, {42, 52, 7, 0.98}, {47, 37, 1, 0.67}, {54, 34, -4, 0.48}, {65, 18, -8, 0.39}, {81, 14, -2, 0.5}, {96, 11, 3, 0.42}}
	for idx, v := range strands {
		n := float64(idx)
		k := int(v[0])
		length := v[1]
		lean := v[2]
		exposure := v[3]
		base := pose.back(k, -2.72, 0)
		thread := func(u float64) point {
			phase := w - 1.24*u - 0.024*float64(k)
			bow := math.Sin(u*4.5-n*0.42+phase) + 0.55*math.Sin(n*0.5+u*7.5-phase)
			pull := 2.7*math.Cos(2*phase-0.28) + 2*math.Sin(phase+0.25)
			x := base.X + curlAspect*(u*(-lean-pull+2.5*bow)-2.3*math.Sin(3.7*u))
			y := base.Y + length*u*(0.94+0.06*math.Cos(w+n)) + u*2.5*math.Sin(2*phase+n*0.6)
			return point{x, y}
		}
		strand := make([]point, 15)
		for j := range strand {
			strand[j] = thread(float64(j) / 14)
		}
		p.line(strand, curlIris, 0.57, exposure*0.59)
		p.line(strand[:7], curlRose, 0.53, exposure*0.5)
		for j := 1.0; j <= (length-1)/10; j++ {
			u := (0.77 + 0.6*j + 0.21*math.Cos(n*5.22+j)) * 10 / length
			if u > 0.95 {
				continue
			}
			q := thread(u)
			d := curlAspect
			if int(j)%2 == 1 {
				d = -d
			}
			d *= 1.63 + 0.6*math.Cos(n+w)
			tip := point{q.X + d*0.81, q.Y + 3.2 + math.Sin(n+w)}
			p.line([]point{q, {q.X + d, q.Y + 0.94}, tip}, curlRose, 0.37, 0.46*exposure)
			if int(j)%2 == 1 || idx%3 != 0 {
				r := 0.52 + 0.29*math.Cos(n*0.6+j)
				c := curlRose
				if idx%3 == 0 {
					c = curlGold
				}
				p.jewel(tip, r, c, 0.85*exposure)
			}
		}
		var u, outer, inner float64
		switch idx {
		case 1:
			u, outer, inner = 0.34, 1.30, 0.94
		case 4:
			u, outer, inner = 0.51, 1.30, 0.94
		case 8:
			u, outer, inner = 0.57, 1.92, 1.3
		default:
			continue
		}
		q := thread(u)
		p.shine(q, 3.6, curlCoral, 0.28)
		p.jewel(q, outer, curlBlood, 0.94)
		p.jewel(point{q.X + 0.21*curlAspect, q.Y - 0.38}, inner, curlCoral, 0.97)
		p.jewel(point{q.X + 0.5*curlAspect, q.Y - 0.81}, 0.67, curlCream, 0.95)
	}
}

func curlSiphosome(p *colonyPicture, pose curlPose) {
	w := pose.phase
	size := func(k int) float64 { return 1 - 0.62*colonyEase((float64(k)-59)/43) }
	sheet := make([]point, 52)
	for i := range sheet {
		k := i
		if i > 51-i {
			k = 51 - i
		}
		k *= 4
		side := 1.0
		if i >= 26 {
			side = -1
		}
		sheet[i] = pose.back(k, side*6.88*size(k), 0)
	}
	p.polygon(sheet, RGB{68, 90, 122}, 0.19)
	for _, s := range []float64{-1, 1} {
		for k := 2; k < 99; k += 4 {
			n := float64(k)
			r := size(k) * (7.7 + 0.71*math.Sin(2.31*n+0.35*s))
			length := 4.1 + 0.57*math.Sin(n+2*s+w)
			q := func(u, v float64) point { return pose.back(k, r*s*v, length*(u+0.23*math.Sin(n*0.9)*v)) }
			outline := []point{q(-0.54, 0.13), q(-0.74, 0.46), q(-0.69, 0.83), q(-0.27, 1), q(0.32, 1.02), q(0.78, 0.81), q(1, 0.45)}
			alpha := 0.14
			if s > 0 {
				alpha = 0.105
			}
			p.polygon(outline, RGB{83, 155, 161}, alpha)
			brightness := 0.32 + 0.21*math.Cos(0.24*n+2*w+0.6*s)
			col := curlIris
			if s > 0 {
				col = curlRose
			}
			p.line(outline[1:], col, 0.59, brightness*0.77)
			p.line(outline[2:4], curlRim, 0.58, 0.19+0.57*brightness)
			p.line([]point{q(-0.1, 0.35), q(0.01, 0.6), q(0.63, 0.76)}, curlRose, 0.38, 0.22)
		}
	}
	stem := make([]point, 26)
	for i := range stem {
		u := float64(i) / 25
		stem[i] = pose.back(i*4, 0.31*math.Sin(22*u+0.38*math.Sin(w)), 0)
	}
	p.line(stem, curlBlood, 2.59, 0.83)
	p.line(stem, curlCoral, 1.06, 0.78)
	clusters := []int{1, 4, 7, 12, 15, 19, 21, 24, 31, 35, 39, 42, 46, 54, 59, 64, 70, 74, 79, 87, 92, 98}
	for i, k := range clusters {
		r := size(k) * (1.65 + 0.57*math.Cos(float64(i)*2.42))
		amplitude := 0.54 + 0.46*math.Cos(float64(i)*1.4+0.67*math.Sin(w)-w*2)
		u := 1.0
		if i == 2 || i == 5 || i == 9 || i == 15 {
			u = 2.34
		}
		q := pose.back(k, -r*1.17*u, 0)
		p.shine(q, 4.15*size(k), curlCoral, 0.105+0.11*amplitude)
		p.line([]point{pose.back(k, 0.3, 0), q}, curlBlood, 2.08*r, 0.89)
		p.jewel(q, 1.1*r, RGB{180, 62, 58}, 0.95)
		p.jewel(pose.back(k, -r*0.54, 0), 1.02*r, RGB{220, 64, 51}, 0.98)
		p.jewel(pose.back(k, -r*u+0.46, -0.53), 0.83*r, curlCoral, 0.96)
		p.jewel(pose.back(k, -r*u+0.8, -0.66), 0.43*r, curlGold, 0.5+amplitude*0.49)
		if i%3 == 1 {
			gem := pose.back(k, 1.33*size(k), 0.47)
			p.jewel(gem, 1.08*size(k), curlRose, 0.9)
			p.jewel(point{gem.X + 0.15*curlAspect, gem.Y - 0.38}, 0.55, curlCream, 0.89)
		}
		if i%4 == 2 || i == 7 {
			bead := pose.back(k, -r*1.46*u, -0.56)
			p.shine(bead, 3.52, curlGold, 0.185)
			p.jewel(bead, 1.03*size(k), curlGold, 0.94)
			p.jewel(point{bead.X + 0.27*curlAspect, bead.Y - 0.1}, 0.51, curlCream, 0.94)
		}
	}
}

func paintCurlScene(canvas *oceanCanvas, time float64) {
	p := &colonyPicture{canvas.pixels}
	t := curlMod(time, 9)
	pose := newCurlPose(t)
	curlTentacles(p, pose)
	curlSiphosome(p, pose)
	for _, side := range []float64{-1, 1} {
		for i := 6; i >= 0; i-- {
			curlBell(p, pose, t, side, float64(i))
		}
	}
	head := func(d, s float64) point { return pose.head(d, s) }
	axis := make([]point, 14)
	for i := range axis {
		k := float64(i) / 13
		axis[i] = head(k*41, 0.13*math.Sin(12*k+pose.phase*2))
	}
	p.line(axis, curlBlood, 1.7, 0.74)
	p.line(axis, RGB{250, 143, 98}, 0.75, 0.88)
	for k := 0; k < 7; k++ {
		p.jewel(head(3.27+6.1*float64(k), 0), 0.54, curlCream, 0.66)
	}
	p.shine(head(43, 0), 3.8, curlGold, 0.2)
	p.jewel(head(40.6, 0), 1.96, curlBlood, 0.96)
	p.jewel(head(41, 0.7), 1.3, curlCoral, 0.95)
	p.line([]point{head(41, 0), head(44, 0.36), head(46.8, 0.66)}, curlGold, 2.5, 0.98)
	p.line([]point{head(42, 0.63), head(46.3, 1.1)}, curlGlint, 0.8, 0.98)
	p.jewel(head(46.7, 0.67), 0.85, curlCream, 1)
}
