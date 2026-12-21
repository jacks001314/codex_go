//go:build windows

package sessionlock

import (
	"encoding/binary"
	"testing"
)

// wtsInfoExBuffer lays out WTSINFOEXW like the API returns it: Level at 0,
// 4 bytes of padding, SessionId at 8, SessionState (WTSActive = 0) at 12 and
// SessionFlags at 16.
func wtsInfoExBuffer(level uint32, flags int32) []byte {
	buffer := make([]byte, 232)
	binary.LittleEndian.PutUint32(buffer[0:4], level)
	binary.LittleEndian.PutUint32(buffer[8:12], 1)
	binary.LittleEndian.PutUint32(buffer[wtsInfoExSessionFlagsOff:wtsInfoExSessionFlagsOff+4], uint32(flags))
	return buffer
}

// An active session has SessionState == WTSActive (0), so a parser that reads
// SessionState instead of SessionFlags reports every unlocked session as locked.
func TestParseWTSInfoExIgnoresSessionState(t *testing.T) {
	buffer := wtsInfoExBuffer(1, wtsSessionStateUnlock)
	if binary.LittleEndian.Uint32(buffer[12:16]) != 0 {
		t.Fatal("test buffer must keep SessionState at WTSActive (0)")
	}
	locked, err := ParseWTSInfoEx(buffer)
	if err != nil || locked {
		t.Fatalf("active unlocked session = %v,%v, want unlocked", locked, err)
	}
}

func TestParseWTSInfoExReadsSessionFlags(t *testing.T) {
	if locked, err := ParseWTSInfoEx(wtsInfoExBuffer(1, wtsSessionStateLock)); err != nil || !locked {
		t.Fatalf("locked state = %v,%v", locked, err)
	}
	if locked, err := ParseWTSInfoEx(wtsInfoExBuffer(1, wtsSessionStateUnlock)); err != nil || locked {
		t.Fatalf("unlocked state = %v,%v", locked, err)
	}
	if _, err := ParseWTSInfoEx(wtsInfoExBuffer(2, wtsSessionStateLock)); err == nil {
		t.Fatal("unsupported level was accepted")
	}
	if _, err := ParseWTSInfoEx(wtsInfoExBuffer(1, 7)); err == nil {
		t.Fatal("unknown lock state was accepted")
	}
	if _, err := ParseWTSInfoEx([]byte{1, 0, 0}); err == nil {
		t.Fatal("short buffer was accepted")
	}
}
