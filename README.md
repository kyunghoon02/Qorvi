# Qorvi

[![go](https://github.com/kyunghoon02/Qorvi/actions/workflows/go.yml/badge.svg)](https://github.com/kyunghoon02/Qorvi/actions/workflows/go.yml)

Qorvi is a Go backend that answers one question about an Ethereum address: how
close is it to an address on the OFAC sanctions list, and what is the evidence?

It keeps its own copy of the OFAC SDN list, checks addresses against it,
follows stored transfers to find paths to listed addresses, and turns the
result into a level through a rule table. A worker re-assesses the addresses on
watchlists and sends an alert when a level rises.

It is a personal project, not a compliance tool. The rules and thresholds are
its own, and it does not replace regulatory screening or risk assessment.

## What It Answers

| Question | Where | Design notes |
| --- | --- | --- |
| Is this address on the list, or was it once? | `GET /v1/screening/addresses/{address}`<br>`POST /v1/screening/addresses` (up to 100) | [sanctions-screening.md](docs/architecture/sanctions-screening.md) |
| Is it connected to a listed address, through which transfers, and for how much at most? | `GET /v1/exposure/addresses/{address}` | [exposure-tracing.md](docs/architecture/exposure-tracing.md) |
| How much attention does it need, and which rule says so? | `GET /v1/risk/addresses/{address}` | [sanctions-risk.md](docs/architecture/sanctions-risk.md) |
| Has any watched address changed? | worker `sanctions-risk-scan`, then the alert pipeline | [sanctions-risk.md](docs/architecture/sanctions-risk.md) |

The design notes are written in Korean. Each one covers the flow, the rules,
the SQL, the tests, the measurements and the limits of its part.

A risk assessment looks like this (shortened):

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
  "incomplete": false,
  "coverage": [
    { "direction": "inbound", "hopsSearched": 3, "addressesVisited": 18, "transfersExamined": 19, "truncated": false }
  ]
}
```

The party and addresses are made up; the response comes from the synthetic
data used for the measurements.

## How It Fits Together

```mermaid
flowchart LR
    OFAC[OFAC SDN list] -->|once a day| SYNC[worker: sanctions-list-sync]
    CHAIN[Ethereum transfers from providers] --> INGEST[workers and webhooks: wallet indexing]
    SYNC --> PG[(PostgreSQL)]
    INGEST --> PG
    PG --> API[Go API]
    API --> SCREEN[screening]
    API --> TRACE[exposure tracing]
    API --> RISK[risk assessment]
    PG --> SCAN[worker: sanctions-risk-scan]
    SCAN -->|assessments| PG
    SCAN --> ALERTS[alert rules: email, Discord, Telegram]
```

The code is a Go workspace of nine modules (Go 1.24). HTTP routing is the
standard library's `net/http`; PostgreSQL access is `pgx`.

| Path | What is in it |
| --- | --- |
| `packages/domain` | Rules with no I/O: address normalisation, the list diff, trace rules, the max amount, the rule table, change detection |
| `packages/providers` | Clients for outside sources, including the streaming parser for the OFAC list |
| `packages/db` | SQL: list sync in one transaction, transfer reads for the trace, stored assessments, alerts |
| `apps/api` | The HTTP API. `cmd/api` wires dependencies and shuts down gracefully; `internal/server` holds handlers, `internal/service` the use cases |
| `apps/workers` | One binary that runs one job per start, chosen by `QORVI_WORKER_MODE` |
| `infra/migrations/postgres` | SQL migrations. `0029` to `0031` are the sanctions tables and indexes |
| `scripts/go-check.sh`, `.github/workflows/go.yml` | The checks, and the CI run that calls them |

The rules live in `packages/domain` and do not know about the database. The
trace loop (`RunExposureTrace`) reads through an interface, `ExposureSource`,
and the rule table (`AssessSanctionsRisk`) takes plain values. The API and the
scan worker both call these two functions, so an address gets the same answer
from either.

## Design Decisions

Each of these is argued in the linked note. In short:

- **The list is copied, and removals are kept.** The sync compares each
  published list with the stored one inside a single transaction, under an
  advisory lock. An address that leaves the list keeps its row with a removal
  time, so the API can answer `delisted`. A list that would remove more than
  half of the stored addresses is refused, because that is what a broken
  download looks like.
- **Missing data is not a clean result.** Without a synced list or transfer
  data the endpoints answer `503`, not an empty result. `not_listed` and
  `none_found` say what was looked at, and every trace reports how far it
  went and whether a limit cut it short.
- **A path has to be possible in time.** Value must arrive at an address
  before it can leave it, so the trace only follows transfers in an order that
  could have carried funds.
- **The trace stops where funds pool.** It does not continue through
  exchanges, bridges and other labelled services, or through addresses with
  more transfers than the per-address limit.
- **The amount is an upper bound.** Funds mix inside an address, so what
  really came from a listed address cannot be known. What can be known is the
  most that could have: the maximum flow of the transfer graph. It is computed
  over every transfer the trace followed, so a small direct transfer does not
  hide a larger one sent around it.
- **A rule table, not a score.** One rule gives one level and an address takes
  the highest. Every level names its rule and carries the transfers behind it.
  A small amount sent in by a listed address lowers the level to `low`, so an
  address is not marked `high` for receiving dust; what an address sends out
  is never lowered.
- **Alerts on change, once.** Each stored assessment has a revision that goes
  up only when the level rises or a new listed address appears. The alert key
  contains the revision, the scan saves before it notifies, and repeated scans
  produce no repeated alerts.

## Tests

```bash
./scripts/go-check.sh
```

This is what CI runs on every pull request: `gofmt`, `go vet`, and
`go test -race` in every module, with a PostgreSQL 16 service. The integration
tests skip themselves when no database is given, so CI has a separate step
that fails unless one of them actually ran. To include them locally:

```bash
QORVI_TEST_POSTGRES_URL=postgres://postgres:postgres@localhost:5433/qorvi ./scripts/go-check.sh
```

| What | How it is checked |
| --- | --- |
| Rules | Table tests with no database |
| Trace against brute force | 2,000 random graphs, compared with a search that tries every path |
| Max amount against brute force | 400 random graphs, compared with the smallest cut found by trying every split |
| SQL | Real PostgreSQL with every migration applied, in a schema created per test |
| Index use | Query plans checked after loading 4,000 wallets and 20,000 transfers |
| List sync | A four-day scenario of additions, removals and returns; four workers at once |
| Scan to alert | Six scans over real tables: cooldown, a rule added later, a new listed address, a delisting |
| The tests themselves | The exposure and risk code was broken on purpose in 42 ways; each one made a test fail |

## Measurements

Measured on synthetic data on one laptop (Apple M4, PostgreSQL 14). These are
not production numbers. Each note states its dataset and what was cross-checked
against plain SQL.

| What | Result |
| --- | --- |
| OFAC list, 129 MB | Parsed in 1.7 s with 3 MB of heap afterwards; first sync 21 s including the download |
| Screening one address | p50 0.11 ms with 1 client, 0.75 ms with 32 |
| Exposure trace, both directions, 3 hops | p50 4.2 ms, p95 6.3 ms; about 1,000 requests per second with 16 clients |
| Risk assessment | p50 1.7 ms, p95 2.2 to 2.4 ms |
| Watchlist scan | 1,000 addresses in about 1.5 s |

The exposure figures predate the max amount and were not repeated on that
dataset.

## Running It

The API and the workers need PostgreSQL, Neo4j and Redis. The compose file
starts all three.

```bash
corepack pnpm dev:infra      # PostgreSQL 16, Neo4j 5, Redis 7 in Docker
corepack pnpm dev:migrate    # apply the migrations
corepack pnpm dev:api        # go run ./apps/api/cmd/api
```

```bash
# copy the OFAC list into PostgreSQL (schedule once a day)
QORVI_WORKER_MODE=sanctions-list-sync corepack pnpm dev:workers

# assess the addresses on watchlists (schedule after the sync)
QORVI_WORKER_MODE=sanctions-risk-scan corepack pnpm dev:workers
```

Settings come from the environment. `packages/config/env.go` lists what the
API and the workers require: the three database URLs and the Clerk keys used by
the authenticated routes. The Go binaries do not read `.env` themselves;
`scripts/dev-stack.sh` sources it and starts everything together.

Without those settings the API starts in a minimal mode on `127.0.0.1:3000`
with no storage, and the sanctions endpoints answer `503`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `QORVI_SANCTIONS_OFAC_SDN_URL` | OFAC's address | Where the list is downloaded from |
| `QORVI_SANCTIONS_SYNC_MAX_REMOVAL_RATIO` | `0.5` | Share of stored addresses one sync may remove |
| `QORVI_SANCTIONS_RISK_SCAN_LIMIT` | `200` | Addresses assessed per scan |

## Limits

- Not a compliance tool. It does not do travel rule messaging, suspicious
  transaction reports, or customer due diligence.
- One list: OFAC SDN. The addresses on it are the ones OFAC published, not
  every address a listed party controls.
- Tracing follows EVM addresses on Ethereum only, and only transfers that are
  stored. A transfer is stored when at least one side is an indexed wallet.
- Service labels come from stored data. There are no mixer labels.
- The levels, rules and small-amount thresholds are this project's choices.
- The max amount is an upper bound inside what the trace followed. Routes
  that change token get no amount, because there is no price data.
- The sanctions endpoints have no authentication or rate limit.
- The workers run once and exit. The schedule is left to whatever runs them.
- Measured on synthetic data only.

## Other Parts of the Repository

The sanctions flow was added to a codebase that already did other things. Those
parts are still here and still tested, but they are not what this README is
about.

- **What the sanctions flow reuses.** Wallet and transfer indexing, entity
  labels, watchlists, alert rules with cooldown and snooze, delivery to email,
  Discord and Telegram, and the job run log.
- **Wallet copilot** (`apps/web`, TypeScript, Next.js). A wallet report with an
  LLM explanation layer and follow-up chat. See
  [docs/wallet-copilot.md](docs/wallet-copilot.md).
- **Trading-oriented signals** (Go, experimental). Cluster scores, shadow
  exits, first connections, nine finding types such as
  `cex_deposit_pressure` and `smart_money_convergence`, a pre-listing
  candidate feed for Korean exchanges, and Stripe billing. They came before the
  sanctions work and have unit tests, but no design notes or measurements like
  the ones above.

## Background

Qorvi started from an interest in how on-chain funds are traced for
anti-money-laundering work: where funds come from, where they go, and whether
they pass through exchanges or bridges along the way. It first grew toward
general wallet intelligence. The sanctions flow is a return to the starting
question, built so that every answer can be traced back to a list entry and a
set of transfers.
