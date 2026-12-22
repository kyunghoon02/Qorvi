# Qorvi

[![go](https://github.com/kyunghoon02/Qorvi/actions/workflows/go.yml/badge.svg)](https://github.com/kyunghoon02/Qorvi/actions/workflows/go.yml)

A Go backend for two anti-money-laundering (AML) checks on Ethereum addresses:
screening against the OFAC sanctions list, and tracing the transfers that
connect an address to a listed one. Every answer shows its evidence: the list
entry, the transfers, and the rule that set the level.

Go 1.24 · `net/http` · PostgreSQL (`pgx`) · GitHub Actions

## What It Does

| Question | Where |
| --- | --- |
| Is this address on the list, or was it once? | `GET /v1/screening/addresses/{address}`<br>`POST /v1/screening/addresses` |
| Is it connected to a listed address, through which transfers, and for how much at most? | `GET /v1/exposure/addresses/{address}` |
| How much attention does it need, and which rule says so? | `GET /v1/risk/addresses/{address}` |
| Has any watched address changed? | worker `sanctions-risk-scan`, then email, Discord or Telegram |

A risk assessment, shortened. The party and addresses are made up.

```json
{
  "address": "0x…08e9",
  "level": "low",
  "reasons": [
    {
      "rule": "small_inbound_from_listed",
      "level": "low",
      "side": "inbound",
      "hops": 2,
      "sanctionedAddress": "0x…eb35",
      "matches": [{ "entityName": "Party 85", "programs": ["CYBER2"], "listedOn": "2024-03-05", "active": true }],
      "maxAmount": { "amount": "0.0283", "tokenSymbol": "ETH" },
      "path": [
        { "from": "0x…eb35", "to": "0x…94e6", "txHash": "0xload50566", "amount": "0.2109", "tokenSymbol": "ETH" },
        { "from": "0x…94e6", "to": "0x…08e9", "txHash": "0xload237612", "amount": "0.0283", "tokenSymbol": "ETH" }
      ]
    }
  ],
  "incomplete": false
}
```

## Architecture

```mermaid
flowchart LR
    OFAC[OFAC SDN list] -->|once a day| SYNC[worker: sanctions-list-sync]
    CHAIN[Ethereum transfers] --> INGEST[wallet indexing]
    SYNC --> PG[(PostgreSQL)]
    INGEST --> PG
    PG --> API[Go API]
    API --> SCREEN[screening]
    API --> TRACE[exposure tracing]
    API --> RISK[risk assessment]
    PG --> SCAN[worker: sanctions-risk-scan]
    SCAN --> ALERTS[alerts]
```

| Path | What is in it |
| --- | --- |
| `packages/domain` | Rules with no I/O: the list diff, trace rules, the max amount, the rule table, change detection |
| `packages/providers` | Outside sources, including a streaming parser for the 129 MB OFAC list |
| `packages/db` | SQL: list sync in one transaction, transfer reads for the trace, stored assessments |
| `apps/api` | HTTP API: handlers, services, wiring, graceful shutdown |
| `apps/workers` | One binary, one job per start, chosen by `QORVI_WORKER_MODE` |

The rules do not know about the database. The trace loop reads through an
interface and the rule table takes plain values, so the API and the scan worker
call the same two functions and give the same answer.

## Design Decisions

- **Removals are kept.** An address that leaves the list keeps its row with a
  removal time, so the API can answer `delisted`. The sync runs in one
  transaction under an advisory lock, and refuses a list that would remove more
  than half of the stored addresses.
- **Missing data is not a clean result.** Without a synced list the endpoints
  answer `503`, not an empty result, and every trace reports how far it looked
  and whether a limit cut it short.
- **A path has to be possible in time.** Value must arrive at an address
  before it can leave it, so the trace follows transfers only in an order that
  could have carried funds.
- **The trace stops where funds pool.** It does not continue through
  exchanges, bridges or addresses with too many transfers.
- **The amount is an upper bound, by maximum flow.** Funds mix inside an
  address, so the most that could have arrived is what can be known. It is
  computed over every transfer the trace followed, so a small direct transfer
  does not hide a larger one sent around it.
- **A rule table, not a score.** One rule gives one level and an address takes
  the highest, so every level names its rule and its transfers. Receiving dust
  from a listed address is `low`; sending to one is never lowered.
- **Alerts on change, once.** A stored assessment has a revision that goes up
  only when the level rises or a new listed address appears. The alert key
  contains the revision, so repeated scans send nothing twice.

The reasoning behind each is in the design notes (in Korean):
[screening](docs/architecture/sanctions-screening.md),
[exposure tracing](docs/architecture/exposure-tracing.md),
[risk assessment](docs/architecture/sanctions-risk.md).

## Verification

| What | How |
| --- | --- |
| Rules | Table tests with no database |
| Trace and max amount | Compared with brute force on 2,000 and 400 random graphs |
| SQL | Real PostgreSQL with every migration applied; query plans checked for index use |
| Concurrency | Four sync workers at once; `go test -race` in every module |
| Scan to alert | Six scans over real tables: cooldown, a rule added later, a new listed address, a delisting |
| The tests themselves | The exposure and risk code was broken on purpose in 42 ways; each made a test fail |

CI runs `gofmt`, `go vet` and `go test -race` with a PostgreSQL service on every
pull request, and fails if the integration tests were skipped.

Measured on one laptop. The transfer data is synthetic, and the trace and risk
results were recomputed in plain SQL and matched.

| What | Result |
| --- | --- |
| OFAC list, 129 MB | Parsed in 1.7 s with 3 MB of heap afterwards |
| Screening one address | p50 0.11 ms |
| Exposure trace, both directions, 3 hops | p50 4.2 ms, about 1,000 requests per second with 16 clients (before the amount step) |
| Risk assessment | p50 1.7 ms |
| Watchlist scan | 1,000 addresses in about 1.5 s |

## Run

```bash
corepack pnpm dev:infra      # PostgreSQL, Neo4j, Redis in Docker
corepack pnpm dev:migrate
corepack pnpm dev:api

QORVI_WORKER_MODE=sanctions-list-sync corepack pnpm dev:workers
QORVI_WORKER_MODE=sanctions-risk-scan corepack pnpm dev:workers

./scripts/go-check.sh        # the checks CI runs
```

Settings are read from the environment; `packages/config/env.go` lists them.

## Scope

A personal project, not a compliance tool. It uses one list (OFAC SDN), its own
rules and thresholds, and the Ethereum transfers stored for indexed wallets. It
covers sanctions screening and exposure tracing only: no customer checks, no
monitoring of behaviour patterns, no travel rule messaging and no suspicious
transaction reports. Each design note ends with its limits.

The repository also holds earlier work that the sanctions flow builds on or
sits beside: wallet indexing, watchlists and alert delivery, a
[wallet copilot](docs/wallet-copilot.md) in TypeScript, and experimental
trading-oriented signals.
