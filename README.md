<div align="center">

<h1>primerouter-cpa</h1>

<p><strong>Reproducible, unprivileged Go CPA sidecar used by PrimeRouter's AMD SEV-SNP Worker exclusively for the <code>kiro_cpa</code> channel.</strong></p>

<p><code>MIT License</code> &nbsp;·&nbsp; <code>Go 1.26</code> &nbsp;·&nbsp; <code>CGO_ENABLED=0</code> &nbsp;·&nbsp; <code>UDS Only</code> &nbsp;·&nbsp; <code>Zero Disk</code></p>

<p>
  <a href="https://github.com/primerouter-labs/primerouter">PrimeRouter Repo</a> ·
  <a href="https://github.com/primerouter-labs/primerouter/blob/main/SECURITY.md">Security Policy</a> ·
  <a href="https://primerouter.com/en/docs/cpa-sidecar-boundary">CPA Sidecar Boundary</a>
</p>

<p><strong>English</strong> · <a href="README.zh-CN.md">简体中文</a> · <a href="README.ru.md">Русский</a></p>

</div>

---

## What Is This Repository?

`primerouter-cpa` is [PrimeRouter](https://github.com/primerouter-labs/primerouter)'s open-source sidecar fork of upstream [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (currently based on `v8.1.36`, MIT License) with embedded `kiro4cpa` (`v1.0.17`, MIT License).

It is **not** a standalone consumer proxy or management dashboard. It builds a single deterministic static Go binary (`./cmd/primerouter-cpa-sidecar`) executed inside PrimeRouter's AMD SEV-SNP **Attested Worker** solely to serve the **`kiro_cpa` channel**.

> **Channel scope:** OpenAI, Anthropic, Google, Antigravity, and API Key channels run natively in PrimeRouter's Worker and **never** interact with this sidecar or pass credentials to it.

## Runtime & Security Boundaries

Inside a production AMD SEV-SNP Worker, `primerouter-cpa-sidecar` is launched and constrained by the open-source Worker host ([`apps/primerouter-attested-worker/src/infrastructure/cpa/sidecar.rs`](https://github.com/primerouter-labs/primerouter/blob/main/apps/primerouter-attested-worker/src/infrastructure/cpa/sidecar.rs)):

- **Zero TCP listeners, zero Web UI, zero Management API:** The sidecar entrypoint (`cmd/primerouter-cpa-sidecar/main.go`) accepts only `--uds` and `--auth-secret`, serving requests exclusively over a private Unix Domain Socket authenticated with a per-process secret (`X-PR-Internal-Secret`).
- **Sealed `memfd` & zero disk persistence:** Worker loads the verified binary into a sealed Linux `memfd`, drops privileges, and injects per-request `kiro_cpa` credentials strictly in TEE RAM without writing accounts or tokens to disk.
- **Worker-enforced outbound egress:** All upstream HTTP traffic is forced through Worker's `127.0.0.1` HTTP `CONNECT` bridge, which enforces port `443`, the route's allowed upstream domain list, public-IP SSRF checks, and Partner egress routing.
- **Worker-signed attestation & receipts:** Worker measures the sidecar binary's SHA-256 and signs `cpa_attestation` (version, Git commit, SHA-256) with its hardware-attested key; Clients display this in **TEE Trust** and can pin specific SHA-256 releases. The sidecar never holds Worker's receipt-signing key—Worker meters upstream responses and signs usage receipts itself.

For the full threat model, see [PrimeRouter SECURITY.md](https://github.com/primerouter-labs/primerouter/blob/main/SECURITY.md) and [CPA Sidecar Boundary](https://primerouter.com/en/docs/cpa-sidecar-boundary).

## Audit Guide (What Changed vs Upstream)

PrimeRouter's additions live cleanly in four directories above upstream `CLIProxyAPI v8.1.36` (plus vendored Go dependencies in `vendor/`):

| Path | Role |
| --- | --- |
| [`cmd/primerouter-cpa-sidecar/`](cmd/primerouter-cpa-sidecar/) | Minimal UDS-only sidecar entrypoint (`--uds`, `--auth-secret`, 53 lines) |
| [`internal/sidecar/`](internal/sidecar/) | Private UDS HTTP server, per-request in-memory auth store, executor wrapper, JSON logging |
| [`internal/facts/`](internal/facts/) | Verbatim upstream usage extraction, structured error classification, and quota snapshot (`v1`) reporting |
| [`internal/kiro4cpa/`](internal/kiro4cpa/) | Embedded `kiro4cpa` (`v1.0.17`) provider, event-stream / SSE translation, reasoning & tool handling, Kiro quota/refresh |

To inspect every non-vendored change relative to upstream `v8.1.36`:

```sh
git diff --stat v8.1.36..HEAD -- ':!vendor/'
```

## Reproducible Build & SHA-256 Verification

You can rebuild the exact Linux/amd64 static binary from this repository and compare its SHA-256 against the `cpa_attestation` digest shown in PrimeRouter Client's **TEE Trust** panel.

1. Match the exact Go version in [`go.mod`](go.mod) (`go 1.26.10`) and check out the exact `gitCommit` reported in `cpa_attestation`.
2. Build with the same deterministic flags used by PrimeRouter's release pipeline:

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

Replace `<VERSION>` and `<COMMIT>` with the `version` and `gitCommit` values displayed in **TEE Trust**. The resulting `sha256sum` must match `binarySha256` byte-for-byte.

## Upstream Attribution & License

- Built on [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (`v8.1.36`), licensed under the [MIT License](LICENSE).
- Includes embedded `kiro4cpa` (`v1.0.17`) under [`internal/kiro4cpa/`](internal/kiro4cpa/) ([MIT License](internal/kiro4cpa/LICENSE)).
- Original upstream CLIProxyAPI documentation and standalone tooling live at the upstream repository; this fork removes unrelated third-party sponsor links and consumer dashboards from its README so auditors can inspect the sidecar surface directly.
