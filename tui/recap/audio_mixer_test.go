package recap

import (
	"math"
	"testing"
)

func TestMixerFadesMuteAndStopsAtSampleEnd(t *testing.T) {
	samples := make([][2]float32, sampleRate/10*2)
	for i := range samples {
		samples[i] = [2]float32{1, -1}
	}
	m := newMixer(samples, sampleRate)
	for i := 0; i < sampleRate/10; i++ {
		left, _ := m.next(false)
		if left != 0 {
			t.Fatalf("mute produced signal at frame %d: %v", i, left)
		}
	}
	var left, right float32
	for i := 0; i < sampleRate/10; i++ {
		left, right = m.next(true)
	}
	if math.Abs(float64(left-1)) > 1e-4 || math.Abs(float64(right+1)) > 1e-4 {
		t.Fatalf("enabled output = (%v, %v), want (1, -1)", left, right)
	}
	left, right = m.next(true)
	if left != 0 || right != 0 {
		t.Fatalf("audio tail did not stop: (%v, %v)", left, right)
	}
}
