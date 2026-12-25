import pathlib
p = pathlib.Path('update/plan_2026_12_25.md')
text = p.read_text(encoding='utf-8')
old = '''## 验证

（随实现补充）
'''
new = '''## 验证

### exec-server Noise 上限提升到 256 (#70350 `91475bb8c5`)

- 改动：`execserver/remote_relay.go`（`maxActiveNoiseRelayStreams` 128→256、新增 `newNoiseRelayOutgoingQueue()`，物理出口队列按活跃流上限分配，`remoteRelayChannelCapacity=128` 保持不变对应 Rust `CHANNEL_CAPACITY`）；`execserver/inbound_noise.go`（`inboundNoiseMaxConnections` 64→256）。
- 回归测试：`execserver/noise_relay_limits_like_rust_test.go` — `TestNoiseRelayLimitsMatchRustLikeRust`、`TestNoiseRelayOutgoingQueueLeavesRoomForLastHandshakeLikeRust`（255 条繁忙流仍能为最后握手留位置）、`TestNoiseRelayActiveStreamLimitResetsOnlyExcessStreamLikeRust`（256 条活跃流后只 reset 第 257 条，拒绝对已有流无影响，释放后新流可握手）。
- 验证：`go vet ./execserver` 通过；`go test ./execserver -run 'TestNoiseRelay|InboundNoise' -count=1` 通过。

### Unix 上 rollout 日志与会话索引仅属主可读 (#70646 `f8cc658d46`)

- 改动：`rollout/rollout.go`（`NewRecorder` 新建目录 `0o755`→`0o700`，日志文件已是 `0o600`，已存在目录/文件权限不变）；`rollout/session_index.go` 已是 `0o600`/`MkdirAll(codexHome, 0o700)`，无需改动。
- 回归测试：`rollout/rollout_permissions_unix_like_rust_test.go`（`//go:build !windows`）— `TestRolloutSessionFilesArePrivateOnCreationLikeRust`，以子进程 `umask 022` 运行，检查新建日志 `0600`、目录 `0700`，并验证恢复追加、二次创建、`session_index.jsonl` 追加/删除后既有权限 `0750`/`0640` 保持不变。
- 验证：`GOOS=linux go vet ./rollout` 与 `GOOS=linux go test -c ./rollout` 通过（Unix 测试在 Linux 交叉编译校验）；本机 `go test ./rollout -count=1` 通过。

### 云配置包加载保留 OAuth 发现超时 (#70373 `1f481f61fd`)

- 改动：`app/config_server_discovery.go`（新增 `errConfigServerOAuthDiscoveryTimeout` 哨兵，`configServerOAuthDiscoveryTimeout` 改为变量便于测试）；`app/config_server_bundle.go`（新增 `configServerDiscoveryLoadError`，把发现超时映射为 `config.CloudConfigLoadTimeout`，其他发现失败为 `config.CloudConfigLoadInternal`，对应 Rust `create_config_server_service`）。
- 回归测试：`app/config_server_discovery_like_rust_test.go` — `TestConfigServerBundleLoadReportsDiscoveryTimeoutLikeRust`（延迟发现返回 `Timeout`，500 响应返回 `Internal`）。
- 验证：`go test ./app -run 'TestConfigServer' -count=1` 通过。

### 跳过锁定的 BitLocker 卷 (#70390 `09f14cb3af`)

- 改动：`sandbox/mxc/prepare_windows.go` — 新增 `inaccessibleVolume`（权限拒绝/缺失、`ERROR_BAD_NETPATH`、`ERROR_CONNECTION_UNAVAIL`、`ERROR_DEVICE_NOT_CONNECTED`、`ERROR_NOT_READY`、`ERROR_NO_MEDIA_IN_DRIVE`、`ERROR_UNRECOGNIZED_VOLUME`、`ERROR_NETWORK_UNREACHABLE`、`ERROR_HOST_UNREACHABLE`、`WSAENETUNREACH`、`WSAEHOSTUNREACH` 以及 `FVE_E_LOCKED_VOLUME = 0x80310000`）、`pruneUnavailableVolumeRoots`（对应 Rust `prune_unavailable_volume_roots`），`expandVolumeRootPaths` 改为返回 error 并跳过不可访问卷根、其他枚举错误返回 `enumerate MXC volume ...`；`PrepareFileSystemPolicy`/`PrepareEntriesPolicy` 在展开前先裁剪读/写卷根。
- 回归测试：`sandbox/mxc/prepare_windows_like_rust_test.go` — `TestInaccessibleVolumeClassifiesLockedBitLockerLikeRust`、`TestPruneUnavailableVolumeRootsLikeRust`、`TestExpandVolumeRootPathsSkipsUnavailableVolumeLikeRust`。
- 验证：`go test ./sandbox/mxc -count=1` 通过；`go build ./...`、`go vet ./sandbox/mxc ./app ./rollout ./execserver` 通过。
'''
assert old in text
p.write_text(text.replace(old, new, 1), encoding='utf-8', newline='\n')
print('plan updated')
