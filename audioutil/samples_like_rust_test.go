package audioutil

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"testing"
)

func TestNormalizedAudioSamplesLikeRust(t *testing.T) {
	first := normalizedAudioSamples(8_000_005, 1, 24_000)
	second := normalizedAudioSamples(25_554_427, 1, 24_000)
	if (first+second)*2 != 64*1024*1024 {
		t.Fatalf("combined bytes = %d, want 64 MiB", (first+second)*2)
	}
	if got := normalizedAudioSamples(3, 1, 48_000); got != 2 {
		t.Fatalf("normalized 3/48000 = %d, want 2", got)
	}
	if got := normalizedAudioSamples(math.MaxUint64, math.MaxUint32, 1); got != math.MaxUint64 {
		t.Fatalf("normalized max = %d, want MaxUint64", got)
	}
}

func pcm16WAV(rate uint32, frames uint32) []byte {
	dataLen := 2 * frames
	wav := make([]byte, 44+dataLen)
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], 36+dataLen)
	copy(wav[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)
	binary.LittleEndian.PutUint16(wav[20:22], 1)
	binary.LittleEndian.PutUint16(wav[22:24], 1)
	binary.LittleEndian.PutUint32(wav[24:28], rate)
	binary.LittleEndian.PutUint32(wav[28:32], 2*rate)
	binary.LittleEndian.PutUint16(wav[32:34], 2)
	binary.LittleEndian.PutUint16(wav[34:36], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], dataLen)
	return wav
}

func TestStreamedWAVSampleCountLikeRust(t *testing.T) {
	wav := pcm16WAV(24_000, 120_000)
	for i := 4; i < 8; i++ {
		wav[i] = 0xff
	}
	for i := 40; i < 44; i++ {
		wav[i] = 0xff
	}
	extra := []byte("LIST\x04\x00\x00\x00INFOJUNK\x01\x00\x00\x00x\x00")
	wav = append(wav[:36], append(extra, wav[36:]...)...)
	url := AudioDataURL("audio/wav", wav)
	got, ok := AudioSampleCount(url)
	if !ok || got != 120_000 {
		t.Fatalf("AudioSampleCount(streamed wav) = %d, %v; want 144000, true", got, ok)
	}
	if tokens := EstimateInlineAudioContextTokens(url); tokens != 50 {
		t.Fatalf("context tokens = %d, want 50", tokens)
	}
}

func TestStreamedFloat16WAVKeepsEncodedFallback(t *testing.T) {
	wav := pcm16WAV(24_000, 2_400)
	for i := 4; i < 8; i++ {
		wav[i] = 0xff
	}
	binary.LittleEndian.PutUint16(wav[20:22], 3)
	for i := 40; i < 44; i++ {
		wav[i] = 0xff
	}
	url := AudioDataURL("audio/wav", wav)
	if _, ok := AudioSampleCount(url); ok {
		t.Fatalf("AudioSampleCount(float16 streamed wav) unexpectedly ok")
	}
	want := (len(url) + 3) / 4
	if got := EstimateInlineAudioContextTokens(url); got != want {
		t.Fatalf("context tokens = %d, want %d", got, want)
	}
}

func shortRIFF() []byte {
	wav := pcm16WAV(48_000, 1_087_488)
	shortSize := uint32(len(wav) - 12)
	binary.LittleEndian.PutUint32(wav[4:8], shortSize)
	return wav
}

func TestShortPCM16RIFFRecoveryLikeRust(t *testing.T) {
	wav := shortRIFF()
	if got, ok := shortPCM16RIFFSamples(wav); !ok || got != 543_744 {
		t.Fatalf("shortPCM16RIFFSamples = %d, %v; want 543744, true", got, ok)
	}
	if got, ok := DecodedAudioSampleCount("audio/wav", wav); !ok || got != 543_744 {
		t.Fatalf("DecodedAudioSampleCount(short riff) = %d, %v", got, ok)
	}
	bad := append([]byte(nil), wav...)
	bad[len(bad)-1] ^= 1
	good := true
	for _, i := range []int{0, 4, 8, 12, 16, 20, 22, 24, 28, 32, 34, 36, 40} {
		bad = append([]byte(nil), wav...)
		bad[i] ^= 1
		if _, ok := shortPCM16RIFFSamples(bad); ok {
			t.Fatalf("shortPCM16RIFFSamples accepted corrupted byte %d", i)
		}
		good = true
	}
	if _, ok := shortPCM16RIFFSamples(wav[:43]); ok {
		t.Fatal("shortPCM16RIFFSamples accepted truncated header")
	}
	_ = good
}

func sampleTestBox(kind string, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[:4], uint32(len(out)))
	copy(out[4:8], kind)
	copy(out[8:], body)
	return out
}

func fullBox(kind string, version byte, body []byte) []byte {
	inner := append([]byte{version, 0, 0, 0}, body...)
	return sampleTestBox(kind, inner)
}

func mp4SimpleASC() []byte {
	// AAC-LC (object type 2), 48 kHz index 3, channel config 2, frameLengthFlag=0.
	return []byte{0x11, 0x90, 0x00}
}

func mp4SampleEntry(codec string, asc []byte) []byte {
	entry := make([]byte, 28)
	binary.BigEndian.PutUint16(entry[8:10], 2)
	binary.BigEndian.PutUint16(entry[10:12], 16)
	binary.BigEndian.PutUint32(entry[20:24], 48000)
	binary.BigEndian.PutUint16(entry[24:26], 2)
	binary.BigEndian.PutUint16(entry[26:28], 16)
	dsi := append([]byte{0x05, byte(len(asc))}, asc...)
	dc := append([]byte{0x04, byte(13 + len(dsi)), 0x40, 0x15, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}, dsi...)
	es := append([]byte{0x03, byte(3 + len(dc)), 0x00, 0x01, 0x00}, dc...)
	esds := fullBox("esds", 0, es)
	return sampleTestBox(codec, append(entry, esds...))
}

func mp4Init(initialSamples uint32, asc []byte) []byte {
	tkhd := fullBox("tkhd", 0, append(make([]byte, 8), []byte{0, 0, 0, 2}...))
	hdlr := fullBox("hdlr", 0, append(make([]byte, 4), []byte("soun")...))
	mdhd := fullBox("mdhd", 0, append(make([]byte, 12), []byte{0, 0, 0xbb, 0x80, 0, 0, 0, 0}...))
	entry := mp4SampleEntry("mp4a", asc)
	stsd := fullBox("stsd", 0, append([]byte{0, 0, 0, 1}, entry...))
	stszBody := make([]byte, 12)
	binary.BigEndian.PutUint32(stszBody[8:12], initialSamples)
	stsz := fullBox("stsz", 0, stszBody)
	stbl := sampleTestBox("stbl", append(append(stsd, stsz...), sampleTestBox("stco", append(make([]byte, 4), make([]byte, 4)...))...))
	minf := sampleTestBox("minf", stbl)
	mdia := sampleTestBox("mdia", append(append(mdhd, hdlr...), minf...))
	trak := sampleTestBox("trak", append(tkhd, mdia...))
	mvhd := fullBox("mvhd", 0, append(make([]byte, 12), []byte{0, 0, 0x3e, 0x80, 0, 0, 0, 0}...))
	return sampleTestBox("moov", append(append(mvhd, trak...), sampleTestBox("mvex", sampleTestBox("trex", append(make([]byte, 4), []byte{0, 0, 0, 2}...)))...))
}

func mustMoov(data []byte) []byte {
	_, _, _, ok := mp4NextBox(data)
	if !ok {
		panic("invalid test moov")
	}
	return data[8:]
}

func mp4Fragment(sampleCount uint32) []byte {
	tfhd := fullBox("tfhd", 0, []byte{0, 0, 0, 2})
	trun := fullBox("trun", 0, []byte{byte(sampleCount >> 24), byte(sampleCount >> 16), byte(sampleCount >> 8), byte(sampleCount), 0, 0, 0, 4})
	traf := sampleTestBox("traf", append(tfhd, trun...))
	return append(sampleTestBox("moof", traf), sampleTestBox("mdat", make([]byte, 8*sampleCount))...)
}

func TestMP4FragmentSampleCountLikeRust(t *testing.T) {
	data := append(mp4Init(0, mp4SimpleASC()), mp4Fragment(4800)...)
	data = append(data, mp4Fragment(2400)...)
	if asc, ok := parseAudioSpecificConfig(mp4SimpleASC()); !ok {
		t.Fatalf("parse ASC failed: %+v", asc)
	}
	if _, ok := mp4AudioTrackID(mustMoov(mp4Init(0, mp4SimpleASC()))); !ok {
		t.Fatalf("audio track ID failed")
	}
	if _, ok := initialAudioSamples(mustMoov(mp4Init(0, mp4SimpleASC())), 2); !ok {
		t.Fatalf("initial audio samples failed")
	}
	if _, ok := mp4AudioSpecificConfig(mustMoov(mp4Init(0, mp4SimpleASC())), 2); !ok {
		t.Fatalf("ASC from movie failed")
	}
	if _, ok := fragmentSamples(sampleTestBox("traf", append(fullBox("tfhd", 0, []byte{0, 0, 0, 2}), fullBox("trun", 0, []byte{0, 0, 0x12, 0xc0, 0, 0, 0, 4})...)), 2); !ok {
		t.Fatalf("fragmentSamples failed")
	}
	got, ok := DecodedAudioSampleCount("audio/mp4", data)
	if !ok || got != 3_686_400 {
		t.Fatalf("DecodedAudioSampleCount fragmented mp4 = %d, %v; want 3686400, true", got, ok)
	}
	if _, ok := DecodedAudioSampleCount("audio/mp4", data[:len(data)-1]); ok {
		t.Fatal("DecodedAudioSampleCount accepted truncated mp4")
	}
}

func TestWebMOpusSampleCountLikeRust(t *testing.T) {
	// Opus TOC: config 16 => 60ms? RFC: config 16..19 -> 2.5,5,10,20ms at 48k.
	// config 16, code 0: 120 samples. 2400 packets => 5 seconds => 120000 at 24k.
	packet := []byte{byte(16 << 3), 0}
	var segment []byte
	fields := []byte{0xd7, 0x81, 0x02, 0x83, 0x81, 0x02, 0x86, 0x86}
	fields = append(fields, []byte("A_OPUS")...)
	entry := append([]byte{0xae, 0x80 | byte(len(fields))}, fields...)
	tracks := append([]byte{0x16, 0x54, 0xae, 0x6b, 0x80 | byte(len(entry))}, entry...)
	segment = append(segment, tracks...)
	cluster := []byte{0x1f, 0x43, 0xb6, 0x75}
	for i := 0; i < 2400; i++ {
		block := append([]byte{0x82, 0x00, 0x00, 0x80}, packet...)
		cluster = append(cluster, 0xa3, 0x80|byte(len(block)))
		cluster = append(cluster, block...)
	}
	// Cluster and Segment sizes exceed 127 bytes, so use 4-byte EBML sizes
	// (0x10 marker in the first size byte). The size describes the body, so
	// compute it before prepending the header bytes.
	clusterBodyLen := len(cluster) - 4
	cluster = append(cluster[:4], append([]byte{0x10, byte(clusterBodyLen >> 16), byte(clusterBodyLen >> 8), byte(clusterBodyLen)}, cluster[4:]...)...)
	segment = append(segment, cluster...)
	segmentBodyLen := len(segment)
	data := append([]byte{0x18, 0x53, 0x80, 0x67, 0x10, byte(segmentBodyLen >> 16), byte(segmentBodyLen >> 8), byte(segmentBodyLen)}, segment...)
	got, ok := DecodedAudioSampleCount("audio/webm", data)
	if !ok || got != 144_000 {
		t.Fatalf("DecodedAudioSampleCount webm = %d, %v; want 144000, true", got, ok)
	}
}

func TestOpusPacketSamplesLikeRust(t *testing.T) {
	cases := []struct {
		toc  byte
		next byte
		want uint64
	}{
		{0, 0, 480},
		{1, 0, 960},
		{8, 0, 960},
		{4<<3 | 3, 6, 2880},
		{16 << 3, 0, 120},
	}
	for _, tc := range cases {
		packet := []byte{tc.toc, tc.next}
		got, ok := opusPacketSamples(packet)
		if !ok || got != tc.want {
			t.Fatalf("opusPacketSamples(%x,%x) = %d, %v; want %d, true", tc.toc, tc.next, got, ok, tc.want)
		}
	}
}

func TestAudioSampleCountRejectsUnsupportedURL(t *testing.T) {
	if _, ok := AudioSampleCount("https://example.com/a.wav"); ok {
		t.Fatal("remote URL should not have samples")
	}
	if _, ok := DecodedAudioSampleCount("audio/wav", []byte(base64.StdEncoding.EncodeToString([]byte("no")))); ok {
		t.Fatal("invalid wav should not have samples")
	}
}
