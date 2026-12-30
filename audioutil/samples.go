package audioutil

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"math/bits"
	"strings"
)

// ResponsesSampleRate is the decoded mono PCM16 sample rate Responses uses
// for every recording (Rust RESPONSES_SAMPLE_RATE).
const ResponsesSampleRate uint64 = 24_000

// MaxResponsesAudioSamples is the 20-minute allowance Responses decodes.
const MaxResponsesAudioSamples = MaxFileAudioDurationSeconds * ResponsesSampleRate

// normalizedAudioSamples rounds once after scaling a container time base so a
// round trip through seconds cannot add a sample to an exact 24 kHz input.
func normalizedAudioSamples(ticks uint64, numerator uint32, denominator uint32) uint64 {
	if denominator == 0 {
		return 0
	}
	scaled := make([]uint64, 0, 3)
	scaled = append(scaled, ticks)
	scaled = mulWideUint(scaled, uint64(numerator))
	scaled = mulWideUint(scaled, ResponsesSampleRate)
	quotient, remainder := divWideUint(scaled, uint64(denominator))
	if len(quotient) > 1 {
		return math.MaxUint64
	}
	result := uint64(0)
	if len(quotient) == 1 {
		result = quotient[0]
	}
	if len(remainder) > 0 && remainder[0] != 0 {
		if result == math.MaxUint64 {
			return math.MaxUint64
		}
		result++
	}
	return result
}

func mulWideUint(value []uint64, multiplier uint64) []uint64 {
	if len(value) == 0 || multiplier == 0 {
		return nil
	}
	carry := uint64(0)
	out := make([]uint64, len(value))
	for i, limb := range value {
		hi, lo := bits.Mul64(limb, multiplier)
		loSum := lo + carry
		if loSum < lo {
			hi++
		}
		out[i] = loSum
		carry = hi
	}
	if carry != 0 {
		out = append(out, carry)
	}
	for len(out) > 1 && out[len(out)-1] == 0 {
		out = out[:len(out)-1]
	}
	return out
}

func divWideUint(value []uint64, divisor uint64) ([]uint64, []uint64) {
	quotient := make([]uint64, len(value))
	remainderLo := uint64(0)
	for i := len(value) - 1; i >= 0; i-- {
		hi, lo := bits.Div64(remainderLo, value[i], divisor)
		quotient[i] = hi
		remainderLo = lo
	}
	for len(quotient) > 1 && quotient[len(quotient)-1] == 0 {
		quotient = quotient[:len(quotient)-1]
	}
	remainder := make([]uint64, 0, 1)
	if remainderLo != 0 {
		remainder = append(remainder, remainderLo)
	}
	return quotient, remainder
}

// AudioSampleCount decodes one audio data URL and returns its decoded 24 kHz
// mono sample count, or false when the container cannot be measured.
func AudioSampleCount(audioURL string) (uint64, bool) {
	metadata, payload, ok := strings.Cut(audioURL, ",")
	if !ok || !IsDataURL(audioURL) {
		return 0, false
	}
	parts := strings.Split(metadata[len("data:"):], ";")
	if len(parts) == 0 {
		return 0, false
	}
	canonicalMIME, ok := CanonicalAudioMIME(strings.TrimSpace(parts[0]))
	if !ok {
		return 0, false
	}
	base64Encoded := false
	for _, part := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(part), "base64") {
			base64Encoded = true
		}
	}
	if !base64Encoded {
		return 0, false
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(data) == 0 {
		return 0, false
	}
	return DecodedAudioSampleCount(canonicalMIME, data)
}

// DecodedAudioSampleCount returns the decoded 24 kHz mono sample count for one
// canonical audio payload.
func DecodedAudioSampleCount(canonicalMIME string, data []byte) (uint64, bool) {
	if len(data) == 0 {
		return 0, false
	}
	switch canonicalMIME {
	case "audio/wav":
		if samples, ok := wavSampleCount(data); ok {
			return samples, true
		}
		return shortPCM16RIFFSamples(data)
	case "audio/mp4":
		return mp4AudioSampleCount(data)
	case "audio/webm":
		return webmOpusSampleCount(data)
	case "audio/mpeg":
		seconds, ok := mp3Duration(data)
		if !ok || seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
			return 0, false
		}
		return uint64(math.Ceil(seconds * float64(ResponsesSampleRate))), true
	case "audio/ogg":
		seconds, ok := oggDuration(data)
		if !ok || seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
			return 0, false
		}
		return uint64(math.Ceil(seconds * float64(ResponsesSampleRate))), true
	default:
		return 0, false
	}
}

// wavSampleCount uses the frames present, with a strict streamed layout that
// requires unknown RIFF and data lengths and a consistent frame header.
func wavSampleCount(data []byte) (uint64, bool) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0, false
	}
	streamed := binary.LittleEndian.Uint32(data[4:8]) == ^uint32(0)
	var sampleRate uint32
	var blockAlign uint16
	formatKnown := false
	offset := 12
	for offset+8 <= len(data) {
		id := string(data[offset : offset+4])
		size := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
		body := offset + 8
		remaining := len(data) - body
		length := int(size)
		if length > remaining {
			length = remaining
		}
		chunk := data[body : body+length]
		switch id {
		case "fmt ":
			if len(chunk) < 16 {
				return 0, false
			}
			encoding := binary.LittleEndian.Uint16(chunk[0:2])
			if encoding == 0xfffe {
				if len(chunk) < 40 || !isWaveExtensibleSubtype(chunk[26:40]) {
					return 0, false
				}
				encoding = binary.LittleEndian.Uint16(chunk[24:26])
			}
			if encoding != 1 && encoding != 3 {
				return 0, false
			}
			sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
			blockAlign = binary.LittleEndian.Uint16(chunk[12:14])
			if sampleRate == 0 || blockAlign == 0 {
				return 0, false
			}
			if streamed {
				channels := binary.LittleEndian.Uint16(chunk[2:4])
				byteRate := binary.LittleEndian.Uint32(chunk[8:12])
				bitsPerSample := binary.LittleEndian.Uint16(chunk[14:16])
				if (encoding == 3 && bitsPerSample != 32 && bitsPerSample != 64) ||
					uint32(channels)*uint32((int(bitsPerSample)+7)/8) != uint32(blockAlign) ||
					sampleRate*uint32(blockAlign) != byteRate {
					return 0, false
				}
			}
			formatKnown = true
		case "data":
			if !formatKnown {
				return 0, false
			}
			stride := int(blockAlign)
			if streamed {
				if size != ^uint32(0) || len(chunk) == 0 || len(chunk)%stride != 0 {
					return 0, false
				}
			} else if int(size) > remaining {
				return 0, false
			}
			return normalizedAudioSamples(uint64(len(chunk)/stride), 1, sampleRate), true
		}
		next := int64(body) + int64(size) + int64(size%2)
		if next > int64(len(data)) || next < 0 {
			return 0, false
		}
		offset = int(next)
	}
	return 0, false
}

// shortPCM16RIFFSamples recovers the canonical PCM16 WAV shape whose RIFF size
// omitted four bytes, requiring consistent metadata and the exact declared data
// payload (Rust short_pcm16_riff_samples).
func shortPCM16RIFFSamples(bytes []byte) (uint64, bool) {
	if len(bytes) <= 44 || string(bytes[:4]) != "RIFF" || string(bytes[8:16]) != "WAVEfmt " || string(bytes[36:40]) != "data" {
		return 0, false
	}
	u16At := func(i int) uint16 { return binary.LittleEndian.Uint16(bytes[i : i+2]) }
	u32At := func(i int) uint32 { return binary.LittleEndian.Uint32(bytes[i : i+4]) }
	channels := u16At(22)
	rate := u32At(24)
	stride := u16At(32)
	dataLen := u32At(40)
	size := uint32(len(bytes) - 8)
	if u32At(4) != size-4 || u32At(16) != 16 || u16At(20) != 1 || u16At(34) != 16 || channels == 0 ||
		uint32(channels)*2 != uint32(stride) || rate == 0 || rate*uint32(stride) != u32At(28) ||
		dataLen != size-36 || dataLen%uint32(stride) != 0 {
		return 0, false
	}
	frames := dataLen / uint32(stride)
	return normalizedAudioSamples(uint64(frames), 1, rate), true
}

func mp4NextBox(data []byte) (kind string, body []byte, rest []byte, ok bool) {
	if len(data) < 8 {
		return "", nil, nil, false
	}
	size := uint64(binary.BigEndian.Uint32(data[:4]))
	kind = string(data[4:8])
	header := uint64(8)
	if size == 0 {
		size = uint64(len(data))
	} else if size == 1 {
		if len(data) < 16 {
			return "", nil, nil, false
		}
		size = binary.BigEndian.Uint64(data[8:16])
		header = 16
	}
	if size < header || size > uint64(len(data)) {
		return "", nil, nil, false
	}
	return kind, data[header:size], data[size:], true
}

func mp4FindBox(data []byte, kind string) ([]byte, bool) {
	return mp4FindBoxWithError(data, kind)
}

func mp4FindBoxWithError(data []byte, kind string) ([]byte, bool) {
	for len(data) > 0 {
		name, body, rest, ok := mp4NextBox(data)
		if !ok {
			return nil, false
		}
		if name == kind {
			return body, true
		}
		data = rest
	}
	return nil, false
}

// fragmentSamples adds the sample_count from each trun whose tfhd names the
// selected audio track (Rust fragment_samples).
func fragmentSamples(data []byte, trackID uint32) (uint64, bool) {
	var samples uint64
	for len(data) > 0 {
		kind, track, rest, ok := mp4NextBox(data)
		if !ok {
			return 0, false
		}
		data = rest
		if kind == "traf" {
			header, ok := mp4FindBox(track, "tfhd")
			if !ok || len(header) < 8 {
				return 0, false
			}
			if binary.BigEndian.Uint32(header[4:8]) != trackID {
				continue
			}
			for len(track) > 0 {
				runKind, run, runRest, ok := mp4NextBox(track)
				if !ok {
					return 0, false
				}
				track = runRest
				if runKind == "trun" {
					if len(run) < 8 {
						return 0, false
					}
					samples += uint64(binary.BigEndian.Uint32(run[4:8]))
				}
			}
		}
	}
	return samples, true
}

// initialAudioSamples returns stsz/stz2 sample_count for the selected track.
func initialAudioSamples(movie []byte, trackID uint32) (uint64, bool) {
	for len(movie) > 0 {
		kind, track, rest, ok := mp4NextBox(movie)
		if !ok {
			return 0, false
		}
		movie = rest
		if kind != "trak" {
			continue
		}
		header, ok := mp4FindBox(track, "tkhd")
		if !ok || len(header) < 1 {
			return 0, false
		}
		idOffset := 0
		switch header[0] {
		case 0:
			idOffset = 12
		case 1:
			idOffset = 20
		default:
			return 0, false
		}
		if len(header) < idOffset+4 {
			return 0, false
		}
		if binary.BigEndian.Uint32(header[idOffset:idOffset+4]) != trackID {
			continue
		}
		table := track
		for _, name := range []string{"mdia", "minf", "stbl"} {
			table, ok = mp4FindBox(table, name)
			if !ok {
				return 0, false
			}
		}
		stsd, ok := mp4FindBox(table, "stsd")
		if !ok || len(stsd) < 8 || binary.BigEndian.Uint32(stsd[4:8]) != 1 {
			return 0, false
		}
		sizes, ok := mp4FindBox(table, "stsz")
		if !ok {
			sizes, ok = mp4FindBox(table, "stz2")
		}
		if !ok || len(sizes) < 12 {
			return 0, false
		}
		return uint64(binary.BigEndian.Uint32(sizes[8:12])), true
	}
	return 0, false
}

// mp4AudioSampleCount validates fragmented MP4 boundaries and counts AAC
// access units, normalizing by the AudioSpecificConfig rate (Rust mp4.rs).
func mp4AudioSampleCount(data []byte) (uint64, bool) {
	var movie []byte
	hadMovie := false
	var fragmentCount uint64
	hadFragment := false
	needsMedia := false
	var mediaBytes uint64
	for len(data) > 0 {
		kind, body, rest, ok := mp4NextBox(data)
		if !ok {
			return 0, false
		}
		data = rest
		switch kind {
		case "moov":
			if hadMovie {
				return 0, false
			}
			movie = body
			hadMovie = true
		case "moof":
			if needsMedia {
				return 0, false
			}
			// The audio track is selected from moov; for fragmented files the
			// selected track id is the single audio track in mvex/trex.
			trackID, ok := mp4AudioTrackID(movie)
			if !ok {
				return 0, false
			}
			count, ok := fragmentSamples(body, trackID)
			if !ok {
				return 0, false
			}
			fragmentCount += count
			hadFragment = true
			needsMedia = true
		case "mdat":
			mediaBytes += uint64(len(body))
			needsMedia = false
		}
	}
	if !hadFragment {
		return mp4DurationSamplesFromMovie(movie)
	}
	trackID, ok := mp4AudioTrackID(movie)
	if !ok {
		return 0, false
	}
	initial, ok := initialAudioSamples(movie, trackID)
	if !ok {
		return 0, false
	}
	samples := initial + fragmentCount
	if needsMedia || samples == 0 || samples > mediaBytes {
		return 0, false
	}
	config, ok := mp4AudioSpecificConfig(movie, trackID)
	if !ok || config.sampleRate == 0 || config.frameSamples == 0 {
		return 0, false
	}
	if config.objectType != 1 && config.objectType != 2 && config.objectType != 4 {
		return 0, false
	}
	return normalizedAudioSamples(samples*uint64(config.frameSamples), 1, config.sampleRate), true
}

type mp4ASC struct {
	objectType   uint8
	sampleRate   uint32
	frameSamples uint32
}

var mp4SampleRates = []uint32{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

func mp4AudioTrackID(movie []byte) (uint32, bool) {
	if len(movie) == 0 {
		return 0, false
	}
	// Prefer the first audio trak discovered through mdia/hdlr.
	for len(movie) > 0 {
		kind, track, rest, ok := mp4NextBox(movie)
		if !ok {
			return 0, false
		}
		movie = rest
		if kind != "trak" {
			continue
		}
		mdia, ok := mp4FindBox(track, "mdia")
		if !ok {
			continue
		}
		hdlr, ok := mp4FindBox(mdia, "hdlr")
		if !ok || len(hdlr) < 12 || string(hdlr[8:12]) != "soun" {
			continue
		}
		tkhd, ok := mp4FindBox(track, "tkhd")
		if !ok || len(tkhd) < 1 {
			return 0, false
		}
		offset := 0
		switch tkhd[0] {
		case 0:
			offset = 12
		case 1:
			offset = 20
		default:
			return 0, false
		}
		if len(tkhd) < offset+4 {
			return 0, false
		}
		return binary.BigEndian.Uint32(tkhd[offset : offset+4]), true
	}
	// Fragmented-only initialization without hdlr details falls back to trex.
	if mvex, ok := mp4FindBox(movie, "mvex"); ok {
		for len(mvex) > 0 {
			kind, body, rest, ok := mp4NextBox(mvex)
			if !ok {
				return 0, false
			}
			mvex = rest
			if kind == "trex" && len(body) >= 8 {
				return binary.BigEndian.Uint32(body[4:8]), true
			}
		}
	}
	return 0, false
}

func mp4AudioSpecificConfig(movie []byte, trackID uint32) (mp4ASC, bool) {
	for len(movie) > 0 {
		kind, track, rest, ok := mp4NextBox(movie)
		if !ok {
			return mp4ASC{}, false
		}
		movie = rest
		if kind != "trak" {
			continue
		}
		tkhd, ok := mp4FindBox(track, "tkhd")
		if !ok || len(tkhd) < 1 {
			return mp4ASC{}, false
		}
		offset := 0
		if tkhd[0] == 0 {
			offset = 12
		} else if tkhd[0] == 1 {
			offset = 20
		} else {
			return mp4ASC{}, false
		}
		if len(tkhd) < offset+4 || binary.BigEndian.Uint32(tkhd[offset:offset+4]) != trackID {
			continue
		}
		mdia, ok := mp4FindBox(track, "mdia")
		if !ok {
			return mp4ASC{}, false
		}
		minf, ok := mp4FindBox(mdia, "minf")
		if !ok {
			return mp4ASC{}, false
		}
		stbl, ok := mp4FindBox(minf, "stbl")
		if !ok {
			return mp4ASC{}, false
		}
		stsd, ok := mp4FindBox(stbl, "stsd")
		if !ok || len(stsd) < 16 {
			return mp4ASC{}, false
		}
		entryKind, entry, _, ok := mp4NextBox(stsd[8:])
		if !ok || (entryKind != "mp4a" && entryKind != "esds") {
			return mp4ASC{}, false
		}
		if len(entry) < 28 {
			return mp4ASC{}, false
		}
		children := entry[28:]
		var esds []byte
		if entryKind == "esds" {
			esds = entry
		} else {
			for len(children) > 0 {
				ck, cb, cr, ok := mp4NextBox(children)
				if !ok {
					return mp4ASC{}, false
				}
				children = cr
				if ck == "esds" {
					esds = cb
					break
				}
			}
		}
		if len(esds) < 4 {
			return mp4ASC{}, false
		}
		decoderSpecific, ok := mp4FindNESDSDescriptor(esds[4:])
		if !ok || len(decoderSpecific) < 2 {
			return mp4ASC{}, false
		}
		return parseAudioSpecificConfig(decoderSpecific)
	}
	return mp4ASC{}, false
}

// mp4FindNESDSDescriptor walks the nested MPEG-4 ES_Descriptor tree until the
// DecoderSpecificInfo (0x05) payload is found.
func mp4FindNESDSDescriptor(data []byte) ([]byte, bool) {
	for offset := 0; offset+2 <= len(data); {
		tag := data[offset]
		offset++
		length := 0
		for i := 0; i < 4 && offset < len(data); i++ {
			b := data[offset]
			offset++
			length = length<<7 | int(b&0x7f)
			if b&0x80 == 0 {
				break
			}
		}
		end := offset + length
		if end > len(data) || end < offset {
			return nil, false
		}
		body := data[offset:end]
		switch tag {
		case 0x03: // ES_Descriptor: ES_ID(2), flags(1), optional fields
			if len(body) < 3 {
				return nil, false
			}
			flags := body[2]
			pos := 3
			if flags&0x80 != 0 {
				pos += 2
			}
			if flags&0x40 != 0 {
				if pos >= len(body) {
					return nil, false
				}
				pos += 1 + int(body[pos])
			}
			if flags&0x20 != 0 {
				pos += 2
			}
			if pos > len(body) {
				return nil, false
			}
			if found, ok := mp4FindNESDSDescriptor(body[pos:]); ok {
				return found, true
			}
		case 0x04: // DecoderConfigDescriptor: 13 bytes before nested descriptors
			if len(body) < 13 {
				return nil, false
			}
			if found, ok := mp4FindNESDSDescriptor(body[13:]); ok {
				return found, true
			}
		case 0x05:
			return body, true
		default:
			// Some encoders place a nested descriptor without the optional ES
			// wrapper; keep scanning nested payloads before giving up.
			if len(body) >= 2 {
				if found, ok := mp4FindNESDSDescriptor(body); ok {
					return found, true
				}
			}
		}
		offset = end
	}
	return nil, false
}

func mp4FindDescriptor(data []byte, tag byte) ([]byte, bool) {
	offset := 0
	for offset+2 <= len(data) {
		current := data[offset]
		offset++
		length := uint32(0)
		for i := 0; i < 4 && offset < len(data); i++ {
			b := data[offset]
			offset++
			length = (length << 7) | uint32(b&0x7f)
			if b&0x80 == 0 {
				break
			}
		}
		end := offset + int(length)
		if end > len(data) || end < offset {
			return nil, false
		}
		if current == tag {
			return data[offset:end], true
		}
		offset = end
	}
	return nil, false
}

func parseAudioSpecificConfig(data []byte) (mp4ASC, bool) {
	reader := bitReader{data: data}
	objectType, ok := reader.read(5)
	if !ok {
		return mp4ASC{}, false
	}
	if objectType == 31 {
		extra, ok := reader.read(6)
		if !ok {
			return mp4ASC{}, false
		}
		objectType = 32 + extra
	}
	freqIndex, ok := reader.read(4)
	if !ok {
		return mp4ASC{}, false
	}
	var sampleRate uint32
	if freqIndex == 15 {
		rate, ok := reader.read(24)
		if !ok {
			return mp4ASC{}, false
		}
		sampleRate = uint32(rate)
	} else if int(freqIndex) < len(mp4SampleRates) {
		sampleRate = mp4SampleRates[freqIndex]
	} else {
		return mp4ASC{}, false
	}
	channelConfig, ok := reader.read(4)
	if !ok {
		return mp4ASC{}, false
	}
	_ = channelConfig
	frameSamples := uint32(1024)
	// GA-specific config carries frameLengthFlag before dependsOnCoreCoder and
	// extensionFlag. The short AAC-LC AudioSpecificConfig is 2 bytes and has no
	// GA flags, which is the common MP4 shape.
	if objectType != 1 && objectType != 2 && objectType != 3 && objectType != 4 {
		return mp4ASC{}, false
	}
	if reader.bitPos+3 <= len(reader.data)*8 {
		frameLengthFlag, _ := reader.read(1)
		if frameLengthFlag != 0 {
			frameSamples = 960
		}
	}
	return mp4ASC{objectType: uint8(objectType), sampleRate: sampleRate, frameSamples: frameSamples}, true
}

type bitReader struct {
	data   []byte
	bitPos int
}

func (r *bitReader) read(count int) (uint64, bool) {
	if count < 0 || r.bitPos+count > len(r.data)*8 {
		return 0, false
	}
	var value uint64
	for i := 0; i < count; i++ {
		byteIndex := (r.bitPos + i) / 8
		bit := (r.data[byteIndex] >> (7 - uint((r.bitPos+i)%8))) & 1
		value = value<<1 | uint64(bit)
	}
	r.bitPos += count
	return value, true
}

func mp4DurationSamplesFromMovie(movie []byte) (uint64, bool) {
	timescale, duration, ok := findMovieHeader(movie, 0, len(movie), 0)
	if !ok || timescale == 0 {
		return 0, false
	}
	return normalizedAudioSamples(duration, 1, timescale), true
}

func webmOpusSampleCount(data []byte) (uint64, bool) {
	timecodeScale := uint64(1_000_000)
	_ = timecodeScale
	var audioTracks int
	var opusTrackID uint64
	var codec string
	hasOpus := false
	// First pass: inspect Tracks for exactly one audio track and Opus codec.
	iterateEBML(data, 0, len(data), func(id uint64, body []byte) bool {
		if id != 0x18538067 { // Segment
			return true
		}
		iterateEBML(body, 0, len(body), func(cid uint64, cbody []byte) bool {
			if cid != 0x1654AE6B { // Tracks
				return true
			}
			iterateEBML(cbody, 0, len(cbody), func(tid uint64, entry []byte) bool {
				if tid != 0xAE {
					return true
				}
				var trackType, trackID uint64
				var entryCodec string
				iterateEBML(entry, 0, len(entry), func(fid uint64, field []byte) bool {
					switch fid {
					case 0x83:
						trackType = readUint(field)
					case 0xD7:
						trackID = readUint(field)
					case 0x86:
						entryCodec = string(field)
					}
					return true
				})
				if trackType == 2 {
					audioTracks++
					opusTrackID = trackID
					if strings.EqualFold(entryCodec, "A_OPUS") {
						hasOpus = true
					}
				}
				return true
			})
			return true
		})
		return true
	})
	_ = codec
	if audioTracks != 1 || !hasOpus || opusTrackID == 0 {
		return 0, false
	}
	var samples uint64
	foundBlocks := false
	iterateEBML(data, 0, len(data), func(id uint64, body []byte) bool {
		if id != 0x18538067 {
			return true
		}
		iterateEBML(body, 0, len(body), func(cid uint64, cbody []byte) bool {
			if cid != 0x1F43B675 { // Cluster
				return true
			}
			iterateEBML(cbody, 0, len(cbody), func(bid uint64, block []byte) bool {
				if bid != 0xA3 { // SimpleBlock
					return true
				}
				track, packet, ok := webmSimpleBlockPacket(block)
				if !ok || track != opusTrackID {
					return true
				}
				count, ok := opusPacketSamples(packet)
				if !ok {
					foundBlocks = false
					return false
				}
				samples += count
				foundBlocks = true
				return true
			})
			return true
		})
		return true
	})
	if !foundBlocks || samples == 0 {
		return 0, false
	}
	return normalizedAudioSamples(samples, 1, 48_000), true
}

func webmSimpleBlockPacket(block []byte) (uint64, []byte, bool) {
	trackLen := 0
	for trackLen < len(block) && trackLen < 8 {
		b := block[trackLen]
		trackLen++
		if b&0x80 != 0 {
			break
		}
	}
	if trackLen == 0 || trackLen == len(block) {
		return 0, nil, false
	}
	track := uint64(0)
	for i := 0; i < trackLen; i++ {
		v := block[i]
		track = track<<8 | uint64(v)
	}
	track &= (1 << (7 * uint(trackLen))) - 1
	header := trackLen + 3
	if len(block) < header {
		return 0, nil, false
	}
	return track, block[header:], true
}

// opusPacketSamples returns the 48 kHz sample count from the Opus TOC
// (RFC 6716 sections 3.1 and 3.2.5).
func opusPacketSamples(packet []byte) (uint64, bool) {
	if len(packet) == 0 {
		return 0, false
	}
	toc := packet[0]
	config := int(toc >> 3)
	var samplesPerFrame uint64
	switch {
	case config <= 11:
		samplesPerFrame = []uint64{480, 960, 1920, 2880}[config%4]
	case config <= 15:
		samplesPerFrame = []uint64{480, 960}[config%2]
	default:
		samplesPerFrame = []uint64{120, 240, 480, 960}[config%4]
	}
	var frames uint64
	switch toc & 3 {
	case 0:
		frames = 1
	case 1, 2:
		frames = 2
	default:
		if len(packet) < 2 {
			return 0, false
		}
		frames = uint64(packet[1] & 0x3f)
	}
	samples := frames * samplesPerFrame
	if samples == 0 || samples > 5760 {
		return 0, false
	}
	return samples, true
}
