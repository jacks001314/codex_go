package recap

import "math"

const sampleRate = 48000

type voice int

const (
	voiceFloor voice = iota
	voiceWash
	voiceSilk
	voiceMallet
)

type note struct {
	voice voice
	pitch uint8
	gain  float64
	on    float64
	off   float64
}

var lightsThroughWaterNotes = [...]note{
	{voiceFloor, 38, 0.67, 0.22, 10.4}, {voiceWash, 45, 0.58, 0.39, 11.1},
	{voiceSilk, 50, 0.6, 0.82, 10.9}, {voiceSilk, 54, 0.46, 1.65, 9.2},
	{voiceSilk, 57, 0.42, 2.1, 10.7}, {voiceSilk, 64, 0.43, 2.8, 10.7},
	{voiceMallet, 69, 0.72, 1.46, 2.9}, {voiceMallet, 74, 0.66, 3.53, 4.8},
	{voiceMallet, 76, 0.49, 5.2, 6.2}, {voiceMallet, 78, 0.59, 7.05, 9.05},
	{voiceMallet, 69, 0.49, 9.62, 11.2}, {voiceFloor, 43, 0.59, 10.1, 20.3},
	{voiceWash, 50, 0.56, 10.3, 20.6}, {voiceSilk, 59, 0.71, 11.2, 19.9},
	{voiceSilk, 66, 0.45, 11.7, 19.7}, {voiceSilk, 69, 0.36, 13.1, 19.4},
	{voiceMallet, 71, 0.65, 12.64, 14.2}, {voiceMallet, 74, 0.61, 14.61, 15.97},
	{voiceMallet, 69, 0.57, 16.64, 18.2}, {voiceMallet, 66, 0.48, 18.36, 20.1},
	{voiceFloor, 45, 0.63, 19.45, 29.1}, {voiceWash, 52, 0.56, 19.9, 29.2},
	{voiceSilk, 54, 0.56, 20.8, 28.6}, {voiceSilk, 61, 0.65, 21.95, 28.45},
	{voiceSilk, 71, 0.34, 23.6, 27.45}, {voiceMallet, 76, 0.67, 22.26, 24.1},
	{voiceMallet, 81, 0.59, 24.3, 25.68}, {voiceMallet, 78, 0.53, 25.84, 27.43},
	{voiceMallet, 76, 0.49, 27.41, 28.91}, {voiceFloor, 38, 0.54, 28.8, 37.3},
	{voiceWash, 50, 0.61, 29.1, 37.8}, {voiceSilk, 57, 0.51, 29.5, 37.3},
	{voiceSilk, 66, 0.51, 30.1, 37.5}, {voiceSilk, 64, 0.38, 32.37, 38.4},
	{voiceMallet, 74, 0.62, 30.41, 32.36}, {voiceMallet, 71, 0.56, 32.71, 34.14},
	{voiceMallet, 69, 0.48, 34.47, 36.1}, {voiceMallet, 66, 0.47, 36.6, 38.4},
}

var recapArc = [...]struct{ at, gain float64 }{
	{0, 0}, {2.9, 0.78}, {11.5, 0.89}, {17.1, 0.95}, {20.8, 0.86},
	{25.2, 1.17}, {29.5, 0.97}, {33.4, 0.83}, {38.1, 0.52}, {40, 0},
}

func ease(t float64) float64 {
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	return t * t * (3 - 2*t)
}

func sampleIndex(seconds float64) int {
	return int(math.Round(seconds * sampleRate))
}

// ComposeScore synthesizes the 48 kHz stereo PCM used by Recap. Each cue moves
// the original musical timeline onto the current card boundaries.
func ComposeScore(cues [5]float64) [][2]float32 {
	original := [...]float64{0, 12.6, 24.3, 32.7, 40}
	retime := func(value float64) float64 {
		index := 0
		for index+1 < len(original)-1 && original[index+1] < value {
			index++
		}
		return cues[index] + (cues[index+1]-cues[index])*(value-original[index])/(original[index+1]-original[index])
	}
	frames := sampleIndex(cues[4])
	mix := make([][2]float32, frames)
	room := make([][2]float32, frames)
	for index, note := range lightsThroughWaterNotes {
		attack, release, level, tone, send, upper := 0.0, 0.0, 0.0, 0.0, float32(0), 0.0
		switch note.voice {
		case voiceFloor:
			attack, release, level, tone, send = 2.4, 3.1, 0.061, 0.17, 0.15
		case voiceWash:
			attack, release, level, tone, send = 2.25, 2.8, 0.03, 0.12, 0.42
		case voiceSilk:
			attack, release, level, tone, send, upper = 1.9, 3.5, 0.027, 0.28, 0.44, 0.14
		case voiceMallet:
			attack, release, level, tone, send, upper = 0.16, 2.3, 0.035, 0.34, 0.38, 0.18
		}
		start := retime(note.on)
		held := retime(note.off) - start
		pan := 0.0
		if note.voice != voiceFloor {
			pan = 0.55 * math.Sin(float64(index)*2.4+0.3)
		}
		omega := 2 * math.Pi * 440 * math.Pow(2, (float64(note.pitch)-69)/12)
		angle := (pan + 1) * 2 * math.Pi / 8
		gains := [2]float32{float32(math.Cos(angle)), float32(math.Sin(angle))}
		first := sampleIndex(start)
		if first >= frames {
			continue
		}
		count := sampleIndex(held + release)
		if first+count > frames {
			count = frames - first
		}
		for offset := 0; offset < count; offset++ {
			t := float64(offset) / sampleRate
			drift := 0.17*math.Sin(2*math.Pi*0.16*t+float64(index)) + 0.26*math.Sin(2*math.Pi*0.047*t+start)
			phase := omega*t + drift
			body := 0.8*math.Sin(phase) + tone*math.Sin(2*phase+0.4) + 0.18*math.Sin(phase+omega*0.0017*t+0.7) + upper*math.Sin(3*phase-0.23)
			envelope := ease(t/math.Min(attack, held*0.64)) * (1 - ease((t-held)/release))
			decay := 1.0
			if note.voice == voiceMallet {
				decay = math.Exp(-t / 2.6)
			}
			sample := float32(body * envelope * decay * note.gain * level)
			for channel := 0; channel < 2; channel++ {
				value := gains[channel] * sample
				mix[first+offset][channel] += value
				room[first+offset][channel] += send * value
			}
		}
	}
	for echo := 1; echo <= 10; echo++ {
		gain := float32(0.39 * math.Pow(0.75, float64(echo-1)))
		for channel := 0; channel < 2; channel++ {
			delay := 0.089*float64(echo) + float64(channel)*0.013 + float64(channel)*0.012*float64(echo)
			if channel == 0 {
				delay = 0.089 * float64(echo)
			}
			start := sampleIndex(delay)
			if start >= len(mix) {
				continue
			}
			for destination := start; destination < len(mix); destination++ {
				source := destination - start
				mix[destination][channel] += gain * room[source][(channel+echo)%2]
			}
		}
	}
	master := float32(math.Pow(10, 2.3/20))
	for index := 0; index+1 < len(recapArc); index++ {
		start := sampleIndex(retime(recapArc[index].at))
		end := sampleIndex(retime(recapArc[index+1].at))
		if start < 0 {
			start = 0
		}
		if end > len(mix) {
			end = len(mix)
		}
		for frame := start; frame < end; frame++ {
			t := ease(float64(frame-start) / float64(max(end-start, 1)))
			gain := master * float32(recapArc[index].gain+(recapArc[index+1].gain-recapArc[index].gain)*t)
			mix[frame][0] *= gain
			mix[frame][1] *= gain
		}
	}
	return mix
}

// PCM16LE converts the synthesized score to the AudioEncodingS16LE format used
// by the existing voice audio device layer.
func PCM16LE(samples [][2]float32) []int16 {
	pcm := make([]int16, len(samples)*2)
	for index, frame := range samples {
		for channel := 0; channel < 2; channel++ {
			value := math.Max(-1, math.Min(1, float64(frame[channel])))
			if value < 0 {
				pcm[index*2+channel] = int16(value * 32768)
			} else {
				pcm[index*2+channel] = int16(value * 32767)
			}
		}
	}
	return pcm
}
