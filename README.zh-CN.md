<div align="center">

<h1>primerouter-cpa</h1>

<p><strong>PrimeRouter AMD SEV-SNP Worker 专用的可复现、降权 Go CPA Sidecar（仅用于 <code>kiro_cpa</code> 渠道）。</strong></p>

<p><code>MIT License</code> &nbsp;·&nbsp; <code>Go 1.26</code> &nbsp;·&nbsp; <code>CGO_ENABLED=0</code> &nbsp;·&nbsp; <code>仅 UDS</code> &nbsp;·&nbsp; <code>零落盘</code></p>

<p>
  <a href="https://github.com/primerouter-labs/primerouter">PrimeRouter 主仓</a> ·
  <a href="https://github.com/primerouter-labs/primerouter/blob/main/SECURITY.md">安全策略</a> ·
  <a href="https://primerouter.com/zh/docs/cpa-sidecar-boundary">CPA Sidecar 安全边界</a>
</p>

<p><a href="https://github.com/primerouter-labs/primerouter-cpa">English</a> · <strong>简体中文</strong> · <a href="README.ru.md">Русский</a></p>

</div>

---

## 这个仓库是什么？

`primerouter-cpa` 是 [PrimeRouter](https://github.com/primerouter-labs/primerouter) 基于上游 [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)（当前基线 `v8.1.31`，MIT 协议）与嵌入式 `kiro4cpa`（`v1.0.12`，MIT 协议）维护的开源 Sidecar 分支。

它**不是**面向个人独立部署的代理软件或 Web 管理面板，只用于编译单个确定性的静态 Go 二进制（`./cmd/primerouter-cpa-sidecar`），运行在 PrimeRouter 的 AMD SEV-SNP **Attested Worker** 内，专门服务 **`kiro_cpa` 渠道**。

> **渠道隔离说明：** OpenAI、Anthropic、Google、Antigravity 以及 API Key 渠道全部由 PrimeRouter 开源 Worker 原生执行，**永远不会**经过本组件，也不会向本组件注入任何凭据。

## 运行形态与安全边界

在生产 AMD SEV-SNP Worker 中，`primerouter-cpa-sidecar` 由开源 Worker 宿主启动并全程约束（源码见 [`apps/primerouter-attested-worker/src/infrastructure/cpa/sidecar.rs`](https://github.com/primerouter-labs/primerouter/blob/main/apps/primerouter-attested-worker/src/infrastructure/cpa/sidecar.rs)）：

- **零 TCP 监听、零 Web UI、零管理接口：** 入口（`cmd/primerouter-cpa-sidecar/main.go`）仅接收 `--uds` 和 `--auth-secret` 两个参数，只通过私有 Unix Domain Socket 接收带进程级密钥（`X-PR-Internal-Secret`）的内部请求。
- **Linux `memfd` 封存与零磁盘持久化：** Worker 验签后将二进制载入封存的 `memfd` 并降权启动，仅在 TEE 加密内存中按请求注入 `kiro_cpa` 凭据，不向磁盘写入任何账号或 Token。
- **Worker 强制出站桥接：** 全部上游 HTTP 流量必须经由 Worker 的 `127.0.0.1` HTTP `CONNECT` 桥出站，强制校验 443 端口、路由级允许域名白名单、公网 IP 防 SSRF 检查及供号方出口路由。
- **Worker 签名证明与收据隔离：** Worker 度量该二进制的 SHA-256 并使用硬件证明绑定的密钥签发 `cpa_attestation`（含版本、Git Commit、SHA-256）；客户端在 **TEE 信任** 界面展示该信息，并支持锁定指定 SHA-256。本组件不持有 Worker 的收据签名私钥，上游用量计量与签名收据均由开源 Worker 宿主独立完成。

完整威胁模型请见 [PrimeRouter SECURITY.md](https://github.com/primerouter-labs/primerouter/blob/main/SECURITY.md) 与 [CPA Sidecar 安全边界文档](https://primerouter.com/zh/docs/cpa-sidecar-boundary)。

## 代码审计导读（相对上游的改动）

PrimeRouter 在上游 `CLIProxyAPI v8.1.31` 之上的全部代码集中在 4 个独立目录（另含 `vendor/` 锁定的 Go 依赖）：

| 目录 | 职责 |
| --- | --- |
| [`cmd/primerouter-cpa-sidecar/`](cmd/primerouter-cpa-sidecar/) | 极简纯 UDS 启动入口（仅 `--uds`、`--auth-secret`，共 53 行） |
| [`internal/sidecar/`](internal/sidecar/) | 私有 UDS HTTP 服务、纯内存按请求凭据存储、执行器封装与结构化 JSON 日志 |
| [`internal/facts/`](internal/facts/) | 原始上游用量事实提取、结构化错误分类与 `quota_snapshot` v1 上报 |
| [`internal/kiro4cpa/`](internal/kiro4cpa/) | 内嵌 `kiro4cpa`（`v1.0.12`）渠道实现、EventStream / SSE 转换、思考块与工具调用处理、Kiro 额度与刷新 |

查看相对上游 `v8.1.31` 的全部非 vendor 改动：

```sh
git diff --stat v8.1.31..HEAD -- ':!vendor/'
```

## 可复现构建与 SHA-256 核验

你可以从本仓库直接重建完全一致的 Linux/amd64 静态二进制，并与 PrimeRouter 客户端 **TEE 信任** 面板里显示的 `cpa_attestation` SHA-256 逐字节比对：

1. 使用与 [`go.mod`](go.mod) 一致的 Go 版本（`go 1.26.10`），检出 `cpa_attestation` 中记录的对应 `gitCommit`。
2. 使用与 PrimeRouter 发布流水线完全相同的确定性构建参数编译：

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
  -mod=vendor \
  -trimpath \
  -buildvcs=false \
  -ldflags="-s -w -buildid= -X main.version=<VERSION> -X main.gitCommit=<COMMIT>" \
  -o primerouter-cpa-sidecar \
  ./cmd/primerouter-cpa-sidecar

sha256sum primerouter-cpa-sidecar
```

将 `<VERSION>` 与 `<COMMIT>` 替换为 **TEE 信任** 中显示的 `version` 和 `gitCommit`，最终算出的 `sha256sum` 应与 `binarySha256` 完全一致。

## 上游致谢与许可证

- 基于 [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)（`v8.1.31`）构建，遵循 [MIT License](LICENSE)。
- [`internal/kiro4cpa/`](internal/kiro4cpa/) 内嵌 `kiro4cpa`（`v1.0.12`），遵循其 [MIT License](internal/kiro4cpa/LICENSE)。
- 上游 CLIProxyAPI 的独立部署说明与桌面生态请直接访问上游仓库；本分支 README 移除了与 Sidecar 无关的第三方赞助广告及消费端面板说明，方便安全审计人员直接核验实际执行面。
