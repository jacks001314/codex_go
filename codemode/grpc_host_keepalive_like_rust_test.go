package codemode

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	codemodev1 "codex_go/codemode/grpc"

	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

// The interval is not a free parameter: Rust's code-mode host client pings every
// 30s with a 10s timeout (codex-rs/core/src/code_mode_host.rs), and the host
// counts pings it considers too frequent. Pin both values so the client cannot
// drift back to the 10s/5s pair that a live SDK run hit.
func TestCodeModeHostKeepaliveMatchesRust(t *testing.T) {
	if codeModeHostKeepaliveInterval != 30*time.Second {
		t.Fatalf("keepalive interval = %v, want Rust's 30s", codeModeHostKeepaliveInterval)
	}
	if codeModeHostKeepaliveTimeout != 10*time.Second {
		t.Fatalf("keepalive timeout = %v, want Rust's 10s", codeModeHostKeepaliveTimeout)
	}
}

// The Rust code-mode host answers HTTP/2 pings and never counts them: tonic and
// hyper install no minimum ping interval. gRPC-Go's default server policy
// instead answers the third ping inside five minutes with
// GOAWAY(ENHANCE_YOUR_CALM, "too_many_pings"), which killed a live SDK turn as
// "code-mode remote host unavailable: ... too_many_pings". The two sub-cases
// below prove the host options differ from the defaults in exactly that way.
func TestGrpcHostServerAcceptsClientPingsLikeRust(t *testing.T) {
	tests := []struct {
		name       string
		options    []grpc.ServerOption
		wantGoAway bool
	}{
		{name: "host options answer pings", options: grpcHostServerOptions(), wantGoAway: false},
		{name: "grpc-go defaults strike pings", options: []grpc.ServerOption{
			grpc.MaxRecvMsgSize(ProtocolMaxFrameBytes),
			grpc.MaxSendMsgSize(ProtocolMaxFrameBytes),
		}, wantGoAway: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			listener := bufconn.Listen(1 << 20)
			server := grpc.NewServer(test.options...)
			codemodev1.RegisterCodeModeHostServer(server, &grpcStdioHostServer{ctx: context.Background()})
			go func() { _ = server.Serve(listener) }()
			defer server.Stop()

			conn, err := listener.Dial()
			if err != nil {
				t.Fatalf("dial host: %v", err)
			}
			defer conn.Close()
			if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
				t.Fatalf("write client preface: %v", err)
			}
			framer := http2.NewFramer(conn, conn)
			if err := framer.WriteSettings(); err != nil {
				t.Fatalf("write settings: %v", err)
			}

			// Four pings with no request stream at all, spaced above the host's
			// one-second floor but far below gRPC-Go's five-minute default: the
			// default policy strikes every one of them.
			ping := [8]byte{}
			pingInterval := 1200 * time.Millisecond
			deadline := time.Now().Add(7 * time.Second)
			pingAt := time.Now().Add(200 * time.Millisecond)
			for time.Now().Before(deadline) {
				if !time.Now().Before(pingAt) {
					if err := framer.WritePing(false, ping); err != nil {
						t.Fatalf("write ping: %v", err)
					}
					pingAt = time.Now().Add(pingInterval)
				}
				_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				frame, err := framer.ReadFrame()
				if err != nil {
					var netErr net.Error
					if errors.As(err, &netErr) && netErr.Timeout() {
						continue
					}
					if errors.Is(err, io.EOF) {
						break
					}
					t.Fatalf("read frame: %v", err)
				}
				switch typed := frame.(type) {
				case *http2.SettingsFrame:
					if !typed.IsAck() {
						if err := framer.WriteSettingsAck(); err != nil {
							t.Fatalf("write settings ack: %v", err)
						}
					}
				case *http2.GoAwayFrame:
					if !test.wantGoAway {
						t.Fatalf("host sent GOAWAY err=%v debug=%q, want the connection kept", typed.ErrCode, typed.DebugData())
					}
					if typed.ErrCode != http2.ErrCodeEnhanceYourCalm {
						t.Fatalf("GOAWAY err = %v, want ENHANCE_YOUR_CALM", typed.ErrCode)
					}
					return
				}
			}
			if test.wantGoAway {
				t.Fatalf("grpc-go defaults never sent GOAWAY, so the host options are not what stops the strikes")
			}
		})
	}
}
