# workload identity 登录错误对齐（2026-12-06）

> 上游真值：`D:\qax\reagent\dev\git\codex` 的 `3ce8141ab3`。

## 1. 覆盖提交

| 提交 | 标题 | Go 落地位置 |
| --- | --- | --- |
| `3fef28219c` (#65145) | Surface TLS failures during workload identity sign-in | `auth/workload_identity.go` |
| `0f5e7be1a7` (#65317) | Show workload identity account details in login status | `auth/workload_identity_status.go`、`app/app.go` |

## 2. 改动

- 新增错误 `workloadErrExchangeTLSFailure`，文案与 Rust
  `WorkloadIdentityError::ExchangeTlsFailure` 逐字一致：
  `Could not establish a secure connection for workload identity sign-in. Check the trusted CA certificates on this host or container.`
- `exchange` 里 `client.Do` 的失败不再一律归为 unavailable，改走
  `classifyWorkloadExchangeError`：TLS 握手/证书校验失败（`*tls.CertificateVerificationError`、
  `x509.UnknownAuthorityError`、`x509.HostnameError`、`x509.CertificateInvalidError`、
  `x509.SystemRootsError`、`tls.RecordHeaderError`、`tls.AlertError`）→ TLS 失败；
  其余（含超时）仍为 unavailable。
- `workloadErrorIsTransient` 增加 TLS 失败：与 Rust 一样保持 transient，超时仍是
  unavailable 且 transient。

## 3. 验证

| 命令 | 结果 |
| --- | --- |
| `go build ./...` | 通过 |
| `go test ./auth -run Workload -count=1` | 通过（新增 `TestWorkloadIdentityExchangeClassifiesTLSFailuresLikeRust`：自签证书 → 证书指引文案且 transient；30ms 客户端超时 → unavailable 且 transient） |
| `go test ./auth -count=1` | 通过 |

## 4. `codex login status` 账户明细（#65317）

- 新增 `auth.WorkloadIdentityAccount` 与 `WorkloadIdentityAccountFromAuth`：API 交换读
  `WorkloadIdentityAPIMetadata` 的 `user_id` / `api_project_id`；ChatGPT 交换读
  `ChatGPTUserIDFromAuth`、`account_id`/`chatgpt_account_id` 与 `email`
  （缺失则 `HasEmail=false`）。任一必需标识缺失时返回 `ok=false`，调用方退回通用行。
- 新增 `auth.WorkloadIdentityStatus`，逐字复刻 Rust `workload_identity_status` 的四种输出：
  `Logged in using workload identity` / `ChatGPT principal ID:` + `Workspace ID:` +
  可选 `Account email:` / `API service account ID:` + `API project ID:`。
- `app/app.go` 的 `login status` 分支在 `auth.IsWorkloadIdentitySelected()` 时先打印上述块
  并退出 0，不再落到 `API key configured - sk-***` 或 `Logged in using ChatGPT`。

验证补充：`go test ./auth -run 'WorkloadIdentityStatus|WorkloadIdentityAccountFromAuth'`
覆盖 Rust 的三个快照向量 + 元数据缺失场景；`go test ./app -run TestLoginStatus` 通过。
