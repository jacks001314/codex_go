//go:build cgo

package recap

import (
	"encoding/binary"
	"math"
	"sync/atomic"

	"github.com/gen2brain/malgo"
)

// playbackDevice is the cgo miniaudio implementation of Audio. The mixer
// performs linear resampling and a 100ms mute ramp inside the audio callback.
type playbackDevice struct {
	context *malgo.AllocatedContext
	device  *malgo.Device
	samples [][2]float32
	enabled atomic.Bool
	failed  atomic.Bool
	mixer   *mixer
}

func OpenAudio(samples [][2]float32, enabled bool) (Audio, error) {
	context, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, err
	}
	config := malgo.DefaultDeviceConfig(malgo.Playback)
	config.Playback.Format = malgo.FormatF32
	config.Playback.Channels = 2
	config.SampleRate = sampleRate
	output := &playbackDevice{context: context, samples: samples, mixer: newMixer(samples, sampleRate)}
	output.enabled.Store(enabled)
	output.device, err = malgo.InitDevice(context.Context, config, malgo.DeviceCallbacks{Data: output.data})
	if err != nil {
		_ = context.Uninit()
		return nil, err
	}
	if err := output.device.Start(); err != nil {
		output.device.Uninit()
		_ = context.Uninit()
		return nil, err
	}
	return output, nil
}

func (d *playbackDevice) SetEnabled(enabled bool) { d.enabled.Store(enabled) }

func (d *playbackDevice) Close() error {
	if d == nil || d.device == nil {
		return nil
	}
	_ = d.device.Stop()
	d.device.Uninit()
	d.device = nil
	return d.context.Uninit()
}

func (d *playbackDevice) data(out, _ []byte, frames uint32) {
	d.mixer.mu.Lock()
	defer d.mixer.mu.Unlock()
	if d.failed.Load() {
		for i := range out {
			out[i] = 0
		}
		return
	}
	for outputFrame := uint32(0); outputFrame < frames; outputFrame++ {
		left, right := d.mixer.next(d.enabled.Load())
		offset := int(outputFrame) * 8
		binary.LittleEndian.PutUint32(out[offset:], math.Float32bits(left))
		binary.LittleEndian.PutUint32(out[offset+4:], math.Float32bits(right))
	}
}

func minF32(a, b float32) float32 {
	if a < b {
		return a
	}
	return b
}
func maxF32(a, b float32) float32 {
	if a > b {
		return a
	}
	return b
}
