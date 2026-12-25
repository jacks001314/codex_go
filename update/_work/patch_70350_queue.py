import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

replace_once(
    'execserver/remote_relay.go',
    "\toutgoing := make(chan []byte, maxActiveNoiseRelayStreams)\n",
    "\toutgoing := newNoiseRelayOutgoingQueue()\n",
)

replace_once(
    'execserver/remote_relay.go',
    "func queueRelayReset(outgoing chan<- []byte, streamID string) {",
    "// newNoiseRelayOutgoingQueue builds the shared physical outgoing queue for\n"
    "// one relay connection. Rust #70350 sizes it to the active stream limit so\n"
    "// 255 busy streams can each queue a frame while still leaving room for the\n"
    "// last handshake.\n"
    "func newNoiseRelayOutgoingQueue() chan []byte {\n"
    "\treturn make(chan []byte, maxActiveNoiseRelayStreams)\n"
    "}\n"
    "\n"
    "func queueRelayReset(outgoing chan<- []byte, streamID string) {",
)
print("patched")
