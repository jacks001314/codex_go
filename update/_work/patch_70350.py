import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

replace_once(
    "execserver/remote_relay.go",
    "\tremoteRelayChannelCapacity             = 128\n\tmaxActiveNoiseRelayStreams             = 128\n",
    "\tremoteRelayChannelCapacity             = 128\n\t// Rust #70350: each relay connection may hold 256 active Noise streams and\n\t// the shared physical outgoing queue matches that limit so 255 busy streams\n\t// can each queue a frame while still leaving room for the last handshake.\n\tmaxActiveNoiseRelayStreams             = 256\n",
)
replace_once(
    "execserver/remote_relay.go",
    "\toutgoing := make(chan []byte, remoteRelayChannelCapacity)\n\tincoming := make(chan remoteRelayIncoming, remoteRelayChannelCapacity)\n",
    "\toutgoing := make(chan []byte, maxActiveNoiseRelayStreams)\n\tincoming := make(chan remoteRelayIncoming, remoteRelayChannelCapacity)\n",
)
replace_once(
    "execserver/inbound_noise.go",
    "\t// inboundNoiseMaxConnections mirrors Rust's listener semaphore of 64.\n\tinboundNoiseMaxConnections = 64\n",
    "\t// inboundNoiseMaxConnections mirrors Rust's listener semaphore (256 after #70350).\n\tinboundNoiseMaxConnections = 256\n",
)

