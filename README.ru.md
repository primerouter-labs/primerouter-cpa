<div align="center">

<h1>primerouter-cpa</h1>

<p><strong>Воспроизводимый непривилегированный Go-сайдкар для AMD SEV-SNP Worker в PrimeRouter (исключительно для канала <code>kiro_cpa</code>).</strong></p>

<p><code>MIT License</code> &nbsp;·&nbsp; <code>Go 1.26</code> &nbsp;·&nbsp; <code>CGO_ENABLED=0</code> &nbsp;·&nbsp; <code>Только UDS</code> &nbsp;·&nbsp; <code>Без диска</code></p>

<p>
  <a href="https://github.com/primerouter-labs/primerouter">Основной репозиторий</a> ·
  <a href="https://github.com/primerouter-labs/primerouter/blob/main/SECURITY.md">Политика безопасности</a> ·
  <a href="https://primerouter.com/ru/docs/cpa-sidecar-boundary">Границы CPA Sidecar</a>
</p>

<p><a href="https://github.com/primerouter-labs/primerouter-cpa">English</a> · <a href="README.zh-CN.md">简体中文</a> · <strong>Русский</strong></p>

</div>

---

## Что это за репозиторий?

`primerouter-cpa` — это открытый форк [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (база `v8.1.31`, лицензия MIT) со встроенным провайдером `kiro4cpa` (`v1.0.12`, MIT), поддерживаемый для [PrimeRouter](https://github.com/primerouter-labs/primerouter).

Это **не** самостоятельный прокси для конечных пользователей и не веб-панель управления. Репозиторий собирает один детерминированный статический бинарник Go (`./cmd/primerouter-cpa-sidecar`), который запускается внутри AMD SEV-SNP **Attested Worker** исключительно для обслуживания канала **`kiro_cpa`**.

> **Изоляция каналов:** каналы OpenAI, Anthropic, Google, Antigravity и API Key работают напрямую в основном Worker PrimeRouter и **никогда** не обращаются к этому сайдкару и не передают ему учётные данные.

## Среда выполнения и границы безопасности

В боевом AMD SEV-SNP Worker процесс `primerouter-cpa-sidecar` запускается и ограничивается открытым хостом Worker ([`apps/primerouter-attested-worker/src/infrastructure/cpa/sidecar.rs`](https://github.com/primerouter-labs/primerouter/blob/main/apps/primerouter-attested-worker/src/infrastructure/cpa/sidecar.rs)):

- **Без TCP-портов, веб-интерфейса и Management API:** точка входа (`cmd/primerouter-cpa-sidecar/main.go`) принимает только `--uds` и `--auth-secret`, обслуживая запросы исключительно по приватному Unix Domain Socket с секретом процесса (`X-PR-Internal-Secret`).
- **Запечатанный `memfd` и нулевая запись на диск:** Worker загружает проверенный бинарник в запечатанный Linux `memfd`, сбрасывает привилегии и передаёт учётные данные `kiro_cpa` только в зашифрованную память TEE на время запроса, без сохранения на диск.
- **Исходящий трафик под контролем Worker:** все исходящие HTTP-соединения проходят через HTTP `CONNECT`-мост Worker на `127.0.0.1`, который проверяет порт `443`, разрешённый список доменов маршрута, защиту от SSRF (только публичные IP) и выходной маршрут партнёра.
- **Аттестация SHA-256 и квитанции на стороне Worker:** Worker вычисляет SHA-256 бинарника и подписывает `cpa_attestation` (версия, Git-коммит, SHA-256) своим аппаратно аттестованным ключом; клиенты показывают эти данные в **TEE Trust** и позволяют закрепить конкретный SHA-256. Сайдкар не имеет доступа к ключу подписи квитанций — учёт токенов и подпись квитанций выполняет сам открытый Worker.

Полная модель угроз описана в [PrimeRouter SECURITY.md](https://github.com/primerouter-labs/primerouter/blob/main/SECURITY.md) и [Границы CPA Sidecar](https://primerouter.com/ru/docs/cpa-sidecar-boundary).

## Карта аудита (отличия от upstream)

Изменения PrimeRouter поверх upstream `CLIProxyAPI v8.1.31` сосредоточены в четырёх каталогах (плюс зафиксированные зависимости Go в `vendor/`):

| Каталог | Назначение |
| --- | --- |
| [`cmd/primerouter-cpa-sidecar/`](cmd/primerouter-cpa-sidecar/) | Минимальная точка входа только для UDS (`--uds`, `--auth-secret`, 53 строки) |
| [`internal/sidecar/`](internal/sidecar/) | Приватный HTTP-сервер на UDS, хранилище ключей в памяти на запрос, обёртка исполнителя и JSON-логирование |
| [`internal/facts/`](internal/facts/) | Извлечение исходной статистики использования, классификация ошибок и снимки квот (`v1`) |
| [`internal/kiro4cpa/`](internal/kiro4cpa/) | Встроенный провайдер `kiro4cpa` (`v1.0.12`), трансляция EventStream / SSE, обработка рассуждений и инструментов, квоты и обновление токенов Kiro |

Посмотреть все изменения без учёта `vendor/` относительно `v8.1.31`:

```sh
git diff --stat v8.1.31..HEAD -- ':!vendor/'
```

## Воспроизводимая сборка и проверка SHA-256

Вы можете пересобрать точный статический бинарник для Linux/amd64 и сравнить его SHA-256 с полем `cpa_attestation` в разделе **TEE Trust** клиента PrimeRouter.

1. Установите версию Go из [`go.mod`](go.mod) (`go 1.26.10`) и переключитесь на точный `gitCommit`, указанный в `cpa_attestation`.
2. Выполните сборку с теми же детерминированными флагами, что и в релизном конвейере PrimeRouter:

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

Подставьте `<VERSION>` и `<COMMIT>` из **TEE Trust**. Полученный `sha256sum` должен побайтово совпадать с `binarySha256`.

## Благодарности и лицензия

- Основан на [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (`v8.1.31`), распространяется по лицензии [MIT](LICENSE).
- Содержит встроенный `kiro4cpa` (`v1.0.12`) в [`internal/kiro4cpa/`](internal/kiro4cpa/) ([лицензия MIT](internal/kiro4cpa/LICENSE)).
- Оригинальная документация и сторонние панели CLIProxyAPI находятся в upstream-репозитории; из README этого форка удалены сторонние спонсорские ссылки и нерелевантные пользовательские руководства, чтобы упростить аудит сайдкара.
