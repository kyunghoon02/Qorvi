# Qorvi

Qorvi is an AI-native wallet analysis product for Ethereum. It combines
deterministic on-chain data collection with an LLM explanation layer so a user
can inspect a wallet, read an evidence-backed report, and ask follow-up
questions without treating the model as the source of truth.

## Background

Qorvi started from an interest in how on-chain funds are traced for
anti-money-laundering (AML) work: where funds come from, where they go, and
whether they pass through exchanges or bridges along the way. The wallet
report, CEX transfer hints, bridge-usage classification, and risk flags grew
out of that starting point, and the project later expanded toward broader
wallet intelligence.

It is a personal project, not a compliance tool. It can check an address
against the OFAC SDN list (see [Sanctions Screening](#sanctions-screening)),
trace how it connects to listed addresses (see
[Exposure Tracing](#exposure-tracing)), and turn both into a level with its
own rule table (see [Risk Assessment](#risk-assessment)). The rules are this
project's own; it does not provide regulatory-grade screening or risk scoring.

## What It Does

- Analyzes an Ethereum wallet over a `7d`, `30d`, or `90d` window.
- Collects native transfers, ERC-20 transfers, contract interactions, and
  receipt/log evidence.
- Classifies swaps, DeFi activity, bridge usage, CEX transfer hints, and
  behavior patterns.
- Reads current holdings plus supported Aave V3, Uniswap V3, and Curve
  positions.
- Persists checkpoints, evidence, historical prices, decoded actions, and
  reports in PostgreSQL.
- Supports follow-up chat using deterministic internal tools over an existing
  analysis snapshot.
- Uses live provider data only. If providers are unavailable, Qorvi returns an
  error rather than mock output.

## Sanctions Screening

A Go worker downloads the OFAC SDN list once a day, keeps the digital currency
addresses in PostgreSQL with their removal history, and the Go API checks
addresses against the stored copy.

```
GET  /v1/screening/addresses/{address}
POST /v1/screening/addresses            # up to 100 addresses
```

Each address comes back as `listed`, `delisted`, or `not_listed`, with the
designated party, sanctions programs, and listing date behind every match, plus
the publication date of the list the answer is based on. `not_listed` means the
address was not on the list; it is not a statement that the address is safe.

Design notes, sync rules, tests, and measurements are in
[docs/architecture/sanctions-screening.md](docs/architecture/sanctions-screening.md).

## Exposure Tracing

Screening only says whether an address is on the list itself. Exposure tracing
follows stored transfers to see whether an address is connected to a listed
one: where its funds came from, and where they went.

```
GET /v1/exposure/addresses/{address}?maxHops=3&direction=both
```

- A path counts only if its transfers are possible in time order: value has to
  arrive at an address before it can leave it.
- The trace stops at exchanges, bridges and other pooled services, and does not
  follow addresses with more transfers than the per-address limit.
- Every finding carries the transfers that make up the path (hash, time,
  amount, token).
- A finding also states the most value that can have moved between the listed
  address and the traced one over the transfers the trace followed. One path
  carries no more than its smallest transfer, and several paths add up, so the
  number is the maximum flow of the transfer graph. It is left out when the
  trace was cut short or the route changes token.
- The response also reports how far the trace looked: addresses visited, where
  it stopped, and whether a limit cut it short. `none_found` means no path was
  found in the stored transfers within those limits, not that the address is
  clean.

Rules, SQL, tests, and measurements are in
[docs/architecture/exposure-tracing.md](docs/architecture/exposure-tracing.md).

## Risk Assessment

A rule table turns the screening result and the traced paths into one level,
from `none` to `critical`, and a worker keeps watchlisted addresses assessed.

```
GET /v1/risk/addresses/{address}?maxHops=3&direction=both
```

- One rule gives one level, and an address takes the highest level among the
  rules that applied: on the list itself is `critical`, a direct transfer with
  a listed address is `high`, two hops away is `medium`, and so on. There is no
  summed score; every level names the rule behind it.
- Each reason carries its evidence: the sanctioned address, the list entry, and
  the transfers of the path.
- What a listed address sent in counts as `low` when no more than a small
  amount can have arrived (0.2 ETH, or 1,000 USDT or USDC), so an address is
  not marked `high` for being sent dust. The reason stays, only the level
  drops. Sending to a listed address is never lowered this way.
- `incomplete` is set when a limit cut the trace short, so the level may be
  lower than it should be.
- The `sanctions-risk-scan` worker assesses the addresses on watchlists, stores
  the result, and sends it through the existing alert pipeline as the
  `sanctions_risk` signal.
- An alert goes out when the level rises or a new sanctioned address appears,
  once per alert rule, however often the scan runs. A level that drops is
  recorded but not announced.

The rule table, change detection, tests, and measurements are in
[docs/architecture/sanctions-risk.md](docs/architecture/sanctions-risk.md).

## Product Flow

1. User enters an Ethereum wallet address.
2. Qorvi runs deterministic indexing and classification.
3. Qorvi generates an evidence-backed report.
4. User asks follow-up questions against the stored snapshot.
5. The LLM explains normalized tool output; it does not invent facts.

## Architecture

```text
User
-> Next.js UI
-> Wallet analysis API
-> Redis queue / quota / cache
-> Provider adapters
-> Classification and risk engine
-> PostgreSQL evidence store
-> LLM summarization
-> Structured wallet report
```

## Key Code Paths

- `apps/web/app/copilot/page.tsx`: wallet copilot route.
- `apps/web/app/copilot-screen.tsx`: main copilot UI.
- `apps/web/app/api/wallet/analyze/*`: analysis job, worker, cron, and health
  routes.
- `apps/web/app/api/wallet/chat/route.ts`: follow-up chat endpoint.
- `apps/web/lib/wallet-copilot/provider.ts`: provider orchestration.
- `apps/web/lib/wallet-copilot/classifier.ts`: transaction and behavior
  classification.
- `apps/web/lib/wallet-copilot/index-repository.ts`: PostgreSQL persistence.
- `apps/web/lib/wallet-copilot/jobs.ts`: async job lifecycle.
- `apps/web/lib/wallet-copilot/llm.ts`: report and answer generation.
- `apps/web/test/wallet-copilot.test.ts`: copilot test suite.

## Supported Questions

- What did this wallet do recently?
- Did this wallet interact with DeFi protocols?
- What swaps or Aave actions were detected?
- What is this wallet holding now?
- Did this wallet use an allowlisted bridge?
- What is the current on-chain performance coverage?
- Did this wallet send funds to a CEX?
- What tokens did this wallet receive the most?
- Is this wallet more like a trader, holder, or DeFi user?

## Runtime Model

- Chain support: Ethereum mainnet only.
- Default provider: Etherscan V2.
- Fallback provider: Alchemy when configured.
- Queue and quota state: Redis or Upstash Redis REST.
- Evidence and snapshots: PostgreSQL.
- Production execution mode: worker queue mode.
- Development fallback: local file storage for cache/job state.

## Core Environment Variables

Provider and RPC:

- `ETHERSCAN_API_KEY`
- `ALCHEMY_API_KEY`
- `ALCHEMY_BASE_URL`
- `ALCHEMY_ETHEREUM_RPC_URL`
- `ETHEREUM_RPC_URL`
- `QORVI_WALLET_PROVIDER`

Runtime and storage:

- `REDIS_URL`
- `POSTGRES_URL`
- `QORVI_WALLET_ANALYSIS_EXECUTION_MODE`
- `QORVI_WALLET_WORKER_SECRET`
- `CRON_SECRET`

LLM:

- `OPENAI_API_KEY`
- `ANTHROPIC_API_KEY`

Limits and tuning:

- `QORVI_PROVIDER_DAILY_BUDGET`
- `QORVI_ANON_ANALYSIS_DAILY_LIMIT`
- `QORVI_AUTH_ANALYSIS_DAILY_LIMIT`
- `QORVI_ANON_CHAT_DAILY_LIMIT`
- `QORVI_AUTH_CHAT_DAILY_LIMIT`
- `QORVI_ETHERSCAN_RATE_LIMIT_MS`
- `QORVI_PROVIDER_TIMEOUT_MS`

For the full production setup, use
[docs/deploy/gcp-wallet-copilot.md](/C:/Github/Qorvi/docs/deploy/gcp-wallet-copilot.md).

## Local Development

Install dependencies:

```bash
corepack pnpm install
```

Create `apps/web/.env.local` with at least:

```bash
ETHERSCAN_API_KEY=your_etherscan_api_key
```

Run the web app:

```bash
corepack pnpm dev:web
```

Open `http://localhost:3000`.

Validation:

```bash
corepack pnpm --filter @qorvi/web typecheck
corepack pnpm --filter @qorvi/web test
```

## Deployment

- Wallet copilot backend lives in `apps/web/app/api/wallet/*`.
- Production target is the GCP single-runtime deployment documented in
  [docs/deploy/gcp-wallet-copilot.md](/C:/Github/Qorvi/docs/deploy/gcp-wallet-copilot.md).
- Production compose file lives at
  [infra/docker/docker-compose.prod.yml](/C:/Github/Qorvi/infra/docker/docker-compose.prod.yml).
- PostgreSQL migrations for copilot persistence live in
  [infra/migrations/postgres/0027_wallet_copilot_index.sql](/C:/Github/Qorvi/infra/migrations/postgres/0027_wallet_copilot_index.sql)
  and
  [infra/migrations/postgres/0028_wallet_copilot_lifetime_coverage.sql](/C:/Github/Qorvi/infra/migrations/postgres/0028_wallet_copilot_lifetime_coverage.sql).
- Keep Terraform state, `tfvars`, and secret env files out of git.

## Limitations

- Ethereum mainnet only.
- Protocol and CEX labels are heuristic, not authoritative.
- Risk scoring is not a security audit.
- Missing pricing or incomplete indexing yields partial coverage.
- Destination-chain balances after bridge activity are not included.
- Alchemy fallback can miss zero-value contract calls that Etherscan `txlist`
  would expose.
- Local file-backed cache/job state is not suitable for multi-instance
  production.
- The LLM must not invent transaction hashes, amounts, labels, counterparties,
  or risk flags.
