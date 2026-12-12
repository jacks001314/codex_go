package audioutil

import "encoding/binary"

// waveExtensibleSubtype is the subtype GUID tail that identifies PCM and IEEE
// float inside a WAVE_FORMAT_EXTENSIBLE format chunk (Rust wav.rs).
var waveExtensibleSubtype = [14]byte{0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}

// WAVDurationSeconds measures the complete PCM or IEEE float frames present in
// a WAV payload, using the native sample rate so sub-sample rounding cannot
// change the duration check. A writer that overstated the data length - FFmpeg
// piping WAV output leaves the RIFF and data lengths unknown - still measures
// what is actually there (Rust `wav_duration_seconds`, #67275).
func WAVDurationSeconds(data []byte) (float64, bool) {
	frames, rate, ok := pcmFrames(data, false)
	if !ok || rate == 0 {
		return 0, false
	}
	return float64(frames) / float64(rate), true
}

// wavDuration mirrors Rust's token-estimate path: a declared duration is
// measured from the frames present, while an unknown or inconsistent length is
// only accepted when the header and frame layout are self-consistent.
func wavDuration(data []byte) (float64, bool) {
	frames, rate, ok := pcmFrames(data, wavLengthsUnknown(data))
	if !ok || rate == 0 {
		return 0, false
	}
	return float64(frames) / float64(rate), true
}

// wavLengthsUnknown reports the FFmpeg-on-a-pipe shape: the audio data chunk
// does not declare the bytes that arrived. A RIFF length that is merely
// inconsistent stays recoverable, because the data chunk itself is complete
// (Rust `short_pcm16_riff_samples`).
func wavLengthsUnknown(data []byte) bool {
	if len(data) < 12 {
		return true
	}
	offset := 12
	for offset+8 <= len(data) {
		id := string(data[offset : offset+4])
		size := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
		body := offset + 8
		if id == "data" {
			return size == ^uint32(0) || int(size) > len(data)-body
		}
		next := int64(body) + int64(size) + int64(size%2)
		if next > int64(len(data)) || next < 0 {
			return true
		}
		offset = int(next)
	}
	return false
}

// pcmFrames walks the RIFF chunks and returns the frame count of the audio data
// plus its sample rate. The streamed mode additionally requires an unknown data
// length and an internally consistent frame layout (Rust `pcm_frames`).
func pcmFrames(data []byte, streamed bool) (uint64, uint32, bool) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0, 0, false
	}
	var sampleRate uint32
	var blockAlign uint16
	formatKnown := false
	offset := 12
	for offset+8 <= len(data) {
		id := string(data[offset : offset+4])
		size := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
		body := offset + 8
		remaining := len(data) - body
		// A streaming WAV header can declare more data than the payload holds.
		length := int(size)
		if length > remaining {
			length = remaining
		}
		chunk := data[body : body+length]
		switch id {
		case "fmt ":
			if len(chunk) < 16 {
				return 0, 0, false
			}
			encoding := binary.LittleEndian.Uint16(chunk[0:2])
			if encoding == 0xfffe {
				if len(chunk) < 40 || !isWaveExtensibleSubtype(chunk[26:40]) {
					return 0, 0, false
				}
				encoding = binary.LittleEndian.Uint16(chunk[24:26])
			}
			if encoding != 1 && encoding != 3 {
				return 0, 0, false
			}
			sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
			blockAlign = binary.LittleEndian.Uint16(chunk[12:14])
			if sampleRate == 0 || blockAlign == 0 {
				return 0, 0, false
			}
			if streamed {
				channels := binary.LittleEndian.Uint16(chunk[2:4])
				byteRate := binary.LittleEndian.Uint32(chunk[8:12])
				bits := binary.LittleEndian.Uint16(chunk[14:16])
				if (encoding == 3 && bits != 32 && bits != 64) ||
					int(channels)*int((int(bits)+7)/8) != int(blockAlign) ||
					sampleRate*uint32(blockAlign) != byteRate {
					return 0, 0, false
				}
			}
			formatKnown = true
		case "data":
			if !formatKnown {
				return 0, 0, false
			}
			stride := int(blockAlign)
			if streamed {
				riffSize := binary.LittleEndian.Uint32(data[4:8])
				if size != ^uint32(0) ||
					(riffSize != ^uint32(0) && int(riffSize) != len(data)-8) ||
					len(chunk) == 0 ||
					len(chunk)%stride != 0 {
					return 0, 0, false
				}
			}
			return uint64(len(chunk) / stride), sampleRate, true
		}
		next := int64(body) + int64(size) + int64(size%2)
		if next > int64(len(data)) || next < 0 {
			return 0, 0, false
		}
		offset = int(next)
	}
	return 0, 0, false
}

func isWaveExtensibleSubtype(subtype []byte) bool {
	if len(subtype) != len(waveExtensibleSubtype) {
		return false
	}
	for i := range waveExtensibleSubtype {
		if subtype[i] != waveExtensibleSubtype[i] {
			return false
		}
	}
	return true
}
