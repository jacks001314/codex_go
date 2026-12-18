package recap

import "sync"

// mixer owns the resampling cursor and the 100 ms mute ramp. Keeping this
// pure Go lets device-free tests verify the exact output of the audio path.
type mixer struct {
	samples  [][2]float32
	step     float64
	gainStep float32
	gain     float32
	cursor   float64
	mu       sync.Mutex
}

func newMixer(samples [][2]float32, outputRate int) *mixer {
	step := float64(sampleRate)
	if outputRate > 0 {
		step /= float64(outputRate)
	}
	gainStep := float32(1 / float64(max(outputRate/10, 1)))
	if outputRate <= 0 {
		gainStep = float32(1 / float64(max(sampleRate/10, 1)))
	}
	return &mixer{samples: samples, step: step, gainStep: gainStep}
}

func (m *mixer) next(enabled bool) (float32, float32) {
	frame := int(m.cursor)
	if frame >= len(m.samples) {
		m.cursor += m.step
		return 0, 0
	}
	next := [2]float32{}
	if frame+1 < len(m.samples) {
		next = m.samples[frame+1]
	}
	fraction := float32(m.cursor - float64(frame))
	m.cursor += m.step
	if enabled {
		m.gain = float32(min(float64(m.gain+m.gainStep), 1))
	} else {
		m.gain = float32(max(float64(m.gain-m.gainStep), 0))
	}
	current := m.samples[frame]
	return (current[0] + (next[0]-current[0])*fraction) * m.gain,
		(current[1] + (next[1]-current[1])*fraction) * m.gain
}
