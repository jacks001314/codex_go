package metrics

// ExecServerClientRequestCountMetric counts caller-side exec-server RPC
// attempts, including local admission and transport failures. It is shared by
// telemetry and the execserver package so the leaf client can record it
// without importing the larger telemetry graph.
const ExecServerClientRequestCountMetric = "exec_server_client_requests_total"

// TurnPreSamplingDurationMetric observes the wait that preceded one sampling
// request, labelled by whether it was the turn's first request (Rust #64799
// `TURN_PRE_SAMPLING_DURATION_METRIC`). It is shared with the turn package so
// the timing state can record it without importing telemetry.
const TurnPreSamplingDurationMetric = "codex.turn.pre_sampling.duration_ms"
