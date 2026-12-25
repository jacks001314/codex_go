import pathlib

path = pathlib.Path("update/plan_2026_12_25.md")
text = path.read_text(encoding="utf-8")
entry = """
### 技能发现超时设界限（宿主与环境执行器）(#70175 `aa2d599e1e`、#70337 `49f90c0444`)

- 改动（宿主 `appserver/skills.go`）：新增 `skillDiscoveryTimeout = 60s`、`errSkillDiscoveryTimeout`、`withSkillDiscoveryTimeout`，以及 `skillDiscoveryStat`/`skillDiscoveryReadFile`/`skillDiscoveryEvalSymlinks` 三个有界查找；`canonicalizeSkillRoot`/`canonicalizeSkillPath` 按 Rust `canonicalize_skill_root` 处理（超时返回错误，其他失败保留未解析路径）；`walkDir`、`walkSymlink`、`dirIdentity`、`entryFromPath`、`loadSkillMetadata`、`agentPluginSkillPathAllowed` 全部改用有界查找；`discoverSkillRoot` 返回 `skillRootDiscoveryOutcome{canonicalRoot, timedOut}`，`SkillsListResponse.SystemRoot`/`SystemRootTimedOut` 与缓存携带系统根结果；`dedupBundledAndHostedSkills` 增加按 `skillConfigDisablesPath`/`skillPathHasSuffix` 解析 bundled 技能名称与路径 opt-out（含系统根超时后的另一种拼写）。
- 改动（执行器 `appserver/skills_remote.go`）：`discoverEnvironmentSkillsWithCaller` 统一包上 `skillDiscoveryTimeoutCaller`（本地与远程 `fs/walk`/`fs/getMetadata`/`fs/readFile` 每次调用都受 60 秒约束）；`websocketRemoteEnvironmentFSCaller` 改为并发安全且可重拨（传输错误 `drop(conn)`、`Retire()` 退役死连接），`dialRemoteSkillWebsocket` 抽出供发现与资源读取复用；`readBoundedClientEnvironmentTextStream` 让发现期流式读取同样受超时约束、发现外的资源读取保持 Rust 的无界 `read_file_stream`；walk 超时返回根级警告并跳过该根，SKILL.md 读取失败改为警告并继续，元数据超时跳过该技能，插件清单探测/读取超时置 `remotePluginDescriptor.TimedOut` 以阻断祖先搜索并跳过该技能。
- 回归测试：`appserver/skill_discovery_bounds_like_rust_test.go`（宿主侧 11 项：`TestStalledSkillReadSkipsOnlyThatSkillLikeRust`、`TestStalledMetadataProbeSkipsSkillLikeRust`、`TestStalledMetadataReadSkipsSkillLikeRust`、`TestStalledRootWalkWarnsAndSkipsRootLikeRust`、`TestStalledRootCanonicalizationSkipsRootLikeRust`、`TestStalledSkillCanonicalizationReportsErrorLikeRust`、`TestStalledPluginRootCanonicalizationSkipsRootLikeRust`、`TestBundledSkillOptOutSurvivesSystemRootTimeoutLikeRust`、`TestSkillsListReportsSystemRootTimeoutLikeRust`、`TestSkillsListStalledSkillDoesNotHideSiblingsLikeRust`、`TestSkillConfigDisablesPathFollowsRuleOrderLikeRust`）；`appserver/skill_discovery_bounds_remote_like_rust_test.go`（执行器侧 5 项：`TestStalledExecutorRootWalkWarnsAndSkipsRootLikeRust`、`TestStalledExecutorSkillReadKeepsHealthySiblingLikeRust`、`TestStalledExecutorMetadataReadSkipsSkillLikeRust`、`TestStalledExecutorPluginManifestSkipsSkillLikeRust`、`TestStalledExecutorManifestProbeStopsAncestorSearchLikeRust`）。
- 验证：`go build ./...`、`go vet ./appserver` 通过；`go test ./appserver -run 'TestStalled'`、`go test ./appserver -run 'Skill|Executor|Environment' -count=1` 通过（`TestSkillsServiceIncludesBundledSystemSkillsRoot`、`TestExecutorCapabilityDiscoveryV2AcquiresInertInventoryAndReusesTurnCacheLikeRust` 在默认 `USERPROFILE` 下受本机 `~/.agents/skills` 污染失败，改用空 `USERPROFILE` 后通过，与本次改动无关）。
"""
assert "### 技能发现超时设界限" not in text
path.write_text(text.rstrip("\n") + "\n" + entry, encoding="utf-8", newline="\n")
print("plan updated")
