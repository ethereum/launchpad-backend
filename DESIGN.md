# launchpad-backend design

A Go service that replaces the Staking Launchpad's dependency on the
beaconcha.in API. It serves the six beaconcha.in v1 endpoints the Launchpad
calls, with the same paths, response envelope and field names, so the
frontend only has to change its base URL. One deployment per network
(Mainnet, Hoodi).

Repository: <https://github.com/ethereum/launchpad-backend>. Images:
`ghcr.io/ethereum/launchpad-backend`.

Read this before contributing. It records what is built, what was decided
and why, and what is left to do.

## Contents

1. [Background](#background)
2. [Status](#status)
3. [Architecture](#architecture)
4. [Decisions](#decisions)
5. [API contract](#api-contract)
6. [Beacon index (api mode)](#beacon-index-api-mode)
7. [Deposit indexer (deposit-indexer mode)](#deposit-indexer-deposit-indexer-mode)
8. [Endpoint implementation notes](#endpoint-implementation-notes)
9. [Metrics](#metrics)
10. [Configuration](#configuration)
11. [Repository layout and workflow](#repository-layout-and-workflow)
12. [CI and releases](#ci-and-releases)
13. [Remaining work](#remaining-work)
14. [Open questions](#open-questions)

## Background

The Launchpad (`github.com/ethereum/staking-launchpad`) uses beaconcha.in for
landing-page statistics, validator lookups on the Actions and Top Up pages,
the withdrawal-credential checker, and the double-deposit check when a
deposit file is uploaded. beaconcha.in now wants payment, so we are replacing
it with this service.

[`docs/beaconchain-audit.md`](docs/beaconchain-audit.md) records every
beaconcha.in call the frontend makes, which response fields it reads (with
units), and how it detects errors. **It is the source of truth for
compatibility.** When in doubt about a field or behaviour, check how the
frontend consumes it there.

Two frontend pull requests, on the `jshufro` fork, target `dev` in
`ethereum/staking-launchpad`:

- `fix/topup-ineligible-beacon-statuses`: Top Up treats exited validators as
  ineligible when they are reported with beacon-API statuses (`exited_*`,
  `withdrawal_*`). Needed because we pass beacon-API statuses through.
- `feat/launchpad-api-url`: adds `REACT_APP_LAUNCHPAD_API_URL`. When it is
  set, API calls go straight to our service on any network, bypassing the
  Netlify proxy. Explorer links keep pointing at beaconcha.in. With it unset,
  nothing changes.

## Status

| Area | State |
|---|---|
| OpenAPI spec (`openapi.yaml`) | Done. Lints clean with Redocly. |
| HTTP server, routing, request validation | Done. |
| Configuration (flags, env, YAML) | Done. |
| Beacon state follower (fetch on head, coalesce, RCU swap) | Done. |
| Beacon index contents and status computation | Done, including the deposit-gap fields (coverage hash, pending deposit and builder pubkeys, optimistic flag). The coverage hash was checked live on Mainnet (Fulu: the payload header's `block_hash`) and Hoodi (Gloas: `latest_block_hash`, which equals the next bid's `parent_block_hash`). |
| Beacon-backed handlers (4 endpoints) | Done: `epoch/latest`, `ethstore/latest`, `validator/{ids}`, `withdrawalCredentials`. |
| Deposit gap and the double-deposit check | Done: `internal/gap` and `internal/api/doubledeposit.go`. Checked live on Mainnet (Fulu): a new deposit was found in a block the state didn't cover yet. Checked live on Hoodi (Gloas): the gap stays valid, and builder and pending-only keys are found. Over about 22 hours on Hoodi, 30 deposits landed in blocks the state didn't cover yet, and each was found within a second. |
| Deposit indexer and Postgres | Done: `internal/store` (goose migrations, cursor, rewind, indexer lock), `internal/depositindexer` (backfill, follow, reorgs, branch checks), network presets, and Postgres in `docker-compose.example.yaml`. Run against a Mainnet archive node (reth); a full backfill takes a few hours. |
| Deposit signature verification | Done: `internal/deposit`, blst. Tested on real Mainnet deposits, valid and invalid. |
| Deposit-backed handler (`validator/eth1/{address}`) | Done: `internal/api/deposits.go`, with the schema, chain and cursor freshness 503s. |
| CI (GitHub Actions, golangci-lint) | Done: `.github/workflows/ci.yml` and `.golangci.yml`. |
| Container image and ghcr releases | Done: `Dockerfile`, `docker-compose.example.yaml` (run against Mainnet) and `.github/workflows/release.yml`. |
| CORS, health checks, Prometheus metrics | Done (`internal/api/cors.go`, `internal/api/health.go`, `internal/api/metrics.go`, `internal/beacon/metrics.go`, `internal/depositindexer/metrics.go`, `internal/gap/metrics.go`). |
| Tested against a real beacon or execution node | Yes: the beacon handlers and the deposit indexer on Mainnet, through Compose, and the deposit gap on Mainnet and Hoodi. |

## Architecture

One binary, `launchpad-backend`, with two subcommands:

```
                      ┌──────────────────────────── api ─────────────────────────────┐
 beacon node ─SSE head─▶ beacon.Indexer ── fetch SSZ state ──▶ BuildIndex ──┐         │
            ◀─GET state─┘                                                   ▼         │
                      │                                   atomic.Pointer[beacon.Index] │
                      │                                                   │           │
 execution node ─poll head, logs by hash─▶ deposit gap (atomic.Pointer) ◀─┤           │
                      │                                                   │           │
 browser ──HTTP──────▶ chi router ─▶ spec validation ─▶ api.Server handlers ┤           │
                      │                                                   ▼           │
                      └──────────────────────────────────────── Postgres (read) ──────┘
                                                                     ▲
 execution node ──eth_getLogs, tx lookups──▶ deposit-indexer ──write─┘
```

- **`api`** serves HTTP. It follows the beacon node itself and holds the
  beacon-derived index in memory. It also follows the execution head for the
  [deposit gap](#deposit-gap-the-double-deposit-check), which the
  double-deposit check needs. It reads Postgres only for
  `validator/eth1/{address}`.
- **`deposit-indexer`** follows the execution node and writes deposit
  contract logs to Postgres. It talks to a beacon node only if `beacon-url`
  is set, once at startup, to check its network.

Several `api` replicas can run against one Postgres. Each replica fetches
beacon states on its own, so N replicas put N times the state-fetch load on
the beacon node(s).

## Decisions

Each decision has its reason. Raise a question before changing one.

| Decision | Reason |
|---|---|
| Match beaconcha.in's API exactly (paths, `{status, data}` envelope, field names) | The frontend then only needs its base URL changed. A cleaner API would mean edits in about six frontend files. |
| Always return arrays for list endpoints, even for one result | beaconcha.in returns a bare object for a single result. Every frontend caller accepts an array. |
| Batch endpoints take at most 100 items, including the double-deposit check | It matches beaconcha.in's limit, so the Launchpad behaves as it does today: a deposit file with more than 100 keys already gets "check unavailable". Raise `maxItems` in the spec if that is ever needed; batching in the frontend is the alternative. |
| Unknown keys and addresses give `200` with `data: []`, never `404` | Top Up treats an empty array as "deposited but not on the beacon chain yet". |
| Pass beacon-API validator statuses through (`active_ongoing`, `exited_slashed`, …) | beaconcha.in's `active_online`/`active_offline` need attestation-liveness tracking, which we don't do. The frontend handles both sets, apart from the Top Up bug fixed in the PR above. |
| Postgres holds **only** the deposit-log index (sender → pubkeys) | That is the only data a beacon node can't serve: the transaction sender is not in consensus state. Everything else can be rebuilt from the beacon node at any time. |
| The double-deposit check (`validator/{pubkeys}/deposits`) is served from the beacon state **plus the deposit logs of the execution blocks the state doesn't cover yet** (the [deposit gap](#deposit-gap-the-double-deposit-check)), never from Postgres | The beacon state alone can miss a deposit even at head: under Gloas, a payload's execution requests are applied only by the next beacon block, so a deposit in the newest payload is in no state yet (reported against Hoodi, which runs Gloas). The gap logs close that window, walked by block hash so they are reorg-safe. The Postgres deposit index can't fill it, because it stays `confirmations` blocks behind. This replaces an earlier decision to use the beacon state alone. |
| Store only each sender's **first** deposit of each pubkey, with a single-row `deposit_cursor` for freshness | The only reader is `validator/eth1/{address}`, which lists a sender's pubkeys in first-deposit order and reports the first deposit's `valid_signature`. Later deposits of the same key (top-ups) are never read. A unique (sender, pubkey) key keeps the first one, and a by-sender page is a single index-only scan even for senders with 100k+ deposits. Freshness is one primary-key lookup, because deposit rows alone can't show how far indexing has got. See [Schema](#schema). |
| `valid_signature` is whether the sender's first deposit of the key had a valid signature | The field is required by the spec, though the frontend doesn't read it. Taking it from the first deposit keeps the query to one index scan. It only differs from "any deposit verified" when a first deposit was invalid and a later one valid, which is rare. |
| Migrations in this repo, embedded, applied at startup when the database is behind | No separate deploy step, and the binary always runs against the schema it expects. An advisory lock serialises concurrent starts. A database newer than the binary is refused. |
| Beacon data is an in-memory index, rebuilt from scratch on **every head** and swapped in with RCU | Freshness: exits, consolidations, compounding upgrades and slashings change state mid-epoch. With once-per-epoch updates, the Actions page would show them up to about 6.4 minutes late and users could pay to submit the same request twice. Rebuilding whole avoids incremental-update bugs, and RCU needs no locks: readers keep the `*Index` they loaded. |
| Fetch states as SSZ, not JSON | Mainnet JSON for about 2M validators is far larger and slower to decode. |
| Coalesce head events while a fetch is in flight | A fetch can take longer than a slot. Afterwards we index only the newest head, never a backlog. |
| `api` listens immediately and reports readiness on `/readyz`, rather than opening its port only after the first index load | A replica that refuses connections looks the same as a dead one, so a liveness check could kill it mid-load, and it would have no health endpoint while stuck. With `/readyz`, load balancers and rolling deploys still send no traffic until the index is ready. API endpoints also return 503 until then, as a safety net. |
| Deposit indexing reads our own execution node | ethPandaOps Xatu was evaluated. It has no ready-made sender-to-deposit table, its public Parquet files lag 1–3 days and can't be filtered server-side, and it would be another third-party dependency. We need our own execution node for live data anyway. |
| oapi-codegen v2.9 with a chi server and strict interface | Typed handlers and response types from the spec, so spec drift fails the build. chi, because Go's `net/http` mux rejects beaconcha.in's overlapping paths. v2.9 supports OpenAPI 3.1 and needs Go 1.26. |
| Request validation by middleware against the embedded spec | Patterns, `maxItems` and ranges live only in `openapi.yaml`. Handlers can assume their inputs are well-formed. |
| cobra and Viper for configuration | One definition per setting gives a flag, an env var and a YAML key. |
| Network parameters (chain ID, deposit contract, start block, genesis fork version) come from a `network` preset, overridable in config, and are checked against an optional beacon node | No standard execution RPC method returns the deposit contract, so the presets and overrides are the source. With `beacon-url` set, `deposit-indexer` reads `/eth/v1/config/deposit_contract` and the genesis, refuses to start on any disagreement, and needs no `network`: it picks the preset with the beacon node's chain ID, or takes the beacon node's values for any other network. Without either setting it refuses to start, so a deployment can't silently index the wrong network. |
| Postgres credentials in config (`database-url`), a different database user per mode | `deposit-indexer` gets a read-write user and `api` a read-only one. Supply it through `LAUNCHPAD_DATABASE_URL` or `PG*` variables from a secret store, and never log it. |
| Prometheus metrics on a separate `metrics-listen` port, covering HTTP usage per operation and the age of both indexes | Index age is what tells you the 503 rules are about to trip. Metrics are labelled by OpenAPI operation, never by path, because paths contain wallet addresses and pubkeys. A separate port keeps metrics off the public network. |
| CI on GitHub Actions: golangci-lint, `go test -race` against a Postgres service, a generated-code drift check, `go mod tidy`, spec lint, image build | Every change is checked the same way, including that `api.gen.go` matches `openapi.yaml`. |
| Rate limiting at Cloudflare, in front of the tunnel, not in the application | Every request already passes through Cloudflare, which can limit per client IP before traffic reaches us. Behind the tunnel the app sees only Cloudflare's addresses, so an in-process limiter would need to trust forwarded headers. The spec still documents `429` for Cloudflare's responses. |
| Container images built and pushed to ghcr.io by GitHub Actions when a `v*` tag is pushed | Releases are reproducible and tied to tags, with no manual image pushes. One distroless image runs either mode. |
| APR formula: `APR = (64 × 82181.25) / sqrt(total_ETH_staked × 1e9)` | The formula ethereum.org uses. 64 is `BASE_REWARD_FACTOR`, and 82181.25 is epochs per year (365.25 days ÷ 384 s). It gives about 2.85% at 34M ETH. |

## API contract

[`openapi.yaml`](openapi.yaml) (OpenAPI 3.1) is the contract. The
conventions in its `info.description` apply everywhere. In brief:

- Every response, success or error, is JSON. Success is
  `{"status":"OK","data":…}`. An error is `{"status":"ERROR: <message>","data":null}`.
- Pubkeys, addresses and credentials are accepted with or without `0x`, with
  hex digits in any case. The prefix itself must be lowercase: `0X` is
  rejected with `400`. Nothing the frontend sends uses it, and Ethereum
  tooling writes `0x`. They are always returned `0x`-prefixed and lowercase.
- Balances are in gwei, as JSON integers. Total stake is in wei, as a JSON
  number. APR is a fraction.
- `FAR_FUTURE_EPOCH` (2^64−1 in consensus) is serialized as
  `9223372036854775807`, as beaconcha.in does.
- Batch endpoints take at most 100 items. List endpoints take
  `limit` (1–200, default 100) and `offset`.
- `503` means data is unavailable or too stale to serve safely (see below).
  `501` is returned by stub handlers only; none remain.

**Spec-first workflow:** to change the API, edit `openapi.yaml`, run
`go generate ./internal/api`, and fix whatever no longer compiles. Never edit
`internal/api/api.gen.go` by hand. Keep the spec lint-clean:
`npx @redocly/cli lint openapi.yaml`.

## Beacon index (api mode)

### What exists

`internal/beacon`:

- `Indexer.Run` first reads `SLOTS_PER_EPOCH` from the beacon node's
  `/eth/v1/config/spec`. If it can't (the request fails, or the value is
  missing or zero), `Run` returns an error and `api` exits, rather than
  serving wrong epochs.
- It then subscribes to `head` SSE events, then indexes the current
  head state once at startup.
- Each head event stores the event and sends a non-blocking wake-up on a
  channel with capacity 1. The worker fetches the state by the event's state
  root.
  - Heads that arrive during a fetch are coalesced.
  - A root that is already indexed is skipped, unless the event's
    `execution_optimistic` flag differs from the index's: then a copy of the
    index with the new flag is published, without fetching the state (see
    [Health and readiness](#health-and-readiness)).
  - At startup, before any head event, the indexer reads the head block's
    header (`/eth/v1/beacon/headers/head`) for its state root and slot, so
    every state is fetched by root.
  - A 404 for the state is retried for about 2 s: Lighthouse announces a
    head about 20 ms before it can serve that state.
  - A missing state, or a state whose slot differs from the head event's,
    counts as a failed fetch and is not published. Publishing it would
    record the wrong state under the event's root, and a repeat of that
    root would then be skipped.
- If no head event arrives for three slots, the indexer subscribes again and
  indexes the head block's state as at startup, unless that is older than
  the index. A proxy can leave the event stream on a node that went silent:
  the connection stays open, and nothing else would notice.
- A new `*Index` is published with `atomic.Pointer.Store`. A failed fetch or
  build is logged and leaves the previous index in place.
- `Indexer.Current()` returns the latest index, or `nil` before the first
  one. The API's index middleware answers `503` while it is `nil` (see
  [Endpoint implementation notes](#endpoint-implementation-notes)).
- `BuildIndex` builds everything the four beacon-backed handlers serve (see
  below), and the deposit-gap fields: coverage hash, pending deposit and
  builder pubkeys (`Index.Deposited`).

### The `Index` contents

An `Index` is immutable after it is published. It keeps the state's
`validators` and `balances` lists and drops the rest of the state, so the
rest of the decoded SSZ can be garbage-collected. Keeping the decoder's
`[]*phase0.Validator` avoids copying 2.4M records on every head. Nothing may
modify them.

Per validator (indexed by validator index), read from those lists:

- `pubkey` (48 bytes) and `withdrawal_credentials` (32 bytes)
- `balance` (from `state.balances`) and `effective_balance`, in gwei
- `slashed`
- `activation_eligibility_epoch`, `activation_epoch`, `exit_epoch` and
  `withdrawable_epoch`
- `status`, computed on lookup from the index's epoch (see below). It is a
  pure function of the validator, its balance and the epoch, and a request
  needs at most 100.

Lookups (built):

- `pubkey → validator index`, a map with a `[48]byte` key
- `withdrawal address → []validator index`, ascending, for validators whose
  credentials start with `0x01` or `0x02` (key: the last 20 bytes). The
  address query pages this slice directly.
- **exact 32-byte credentials** for `withdrawalCredentials/{32-byte value}`:
  - `0x01`/`0x02`: filter the address bucket to validators whose 32-byte
    credentials are exactly equal. Bytes 1–11 must be compared too: the
    deposit contract accepts any credentials, so they need not be zero.
  - Any other prefix: a second map, `credentials → []validator index`, of
    the validators outside the address map.
  - Mainnet in December 2026: 2.38M validators in 147,749 address buckets
    (the largest holds 504k), and only 8,572 with `0x00` credentials in 6,140
    distinct credentials. A map over every full credential would hold
    about 157k keys for no benefit.

Lookups for the deposit gap (built). Before Electra there is no coverage hash, so the deposits endpoint answers 503:

- **pending deposit pubkeys:** the set of pubkeys in `state.pending_deposits`
  (Electra and later), for the double-deposit check. Together with the
  `pubkey → validator index` map, it answers "has this key been deposited?"
  A pubkey can appear in both, e.g. a top-up for an existing validator.
- **builder pubkeys (Gloas):** the set of pubkeys in `state.builders`.
  Builder deposits (withdrawal credentials with prefix `0xB0`) skip
  `pending_deposits` and go straight into the builder registry, so the
  double-deposit check must look there too.
- **coverage hash:** the execution block hash up to which the state has
  applied all execution requests, the starting point of the
  [deposit gap](#deposit-gap-the-double-deposit-check). Electra and Fulu:
  `latest_execution_payload_header.block_hash` (a payload's requests are
  applied in its own block). Gloas: `latest_block_hash`, the last payload
  whose requests a later block applied. It is *not*
  `latest_execution_payload_bid.block_hash`: that is the current block's
  payload, whose requests are not applied yet.

Aggregates for the landing page:

- `epoch = slot / SLOTS_PER_EPOCH`, with `SLOTS_PER_EPOCH` read from the
  beacon node's `/eth/v1/config/spec` at startup (see
  [What exists](#what-exists))
- active validator count, where "active" means
  `activation_epoch <= epoch < exit_epoch`
- the sum of active validators' effective balances, in gwei
- `genesis_time` (a field in the state), for ethstore's `day`, which is
  `floor((now − genesis_time) / 86400)`

**Statuses are not in the SSZ state.** The beacon API derives them, and we
must derive them the same way, relative to the state's epoch. We use
go-eth2-client's `apiv1.ValidatorToState`, the function the library itself
uses when it builds validators from a state. It implements the beacon-API
definitions below:

| Status | Condition |
|---|---|
| `pending_initialized` | `activation_eligibility_epoch == FAR_FUTURE` |
| `pending_queued` | otherwise, `epoch < activation_epoch` |
| `active_ongoing` | `activation_epoch <= epoch < exit_epoch`, `exit_epoch == FAR_FUTURE` |
| `active_exiting` | active, `exit_epoch != FAR_FUTURE`, not slashed |
| `active_slashed` | active, `exit_epoch != FAR_FUTURE`, slashed |
| `exited_unslashed` / `exited_slashed` | `exit_epoch <= epoch < withdrawable_epoch` |
| `withdrawal_possible` | `withdrawable_epoch <= epoch`, balance `> 0` |
| `withdrawal_done` | `withdrawable_epoch <= epoch`, balance `== 0` |

`TestStatus` covers every row, at its boundary epochs. Still to do: check a
handful of real validators against a beacon node's
`/eth/v1/beacon/states/head/validators`.

**Memory:** a Mainnet state is a few hundred MB of SSZ. During a swap the old
index (still being read) and the new one coexist. The estimate is a peak of
1–2 GB. Build the new index in one pass and preallocate the slices and maps
(the validator count is known).

**Measured** (December 2026, Mainnet, Fulu, slot 15886134, 2,423,743
validators, 2 cores):

| Step | Time |
|---|---|
| Fetch the head state as SSZ from a node on the LAN (341 MB) | 4.5 s (1.2 s to first byte) |
| Decode the SSZ (`fulu.BeaconState.UnmarshalSSZ`) | 0.3 s (0.7 s cold) |
| Build the `pubkey → validator index` map | 0.45–0.58 s |
| `BuildIndex` (pubkey map, credential maps, aggregates) | 1.0–1.1 s |
| Fetch the head state over the internet, from the Docker image (December 2026, a remote node) | 19.8 s, 20.8 s to a published index |

Heap with the raw bytes, the decoded state and the map was about 1 GB. After
`BuildIndex`, with the raw bytes and the rest of the state collected, the heap
is 699 MiB: one index. `TestBuildIndexFromStateFile` reproduces these numbers
when `LAUNCHPAD_TEST_STATE` names a Fulu state file. A head
event to a published index takes about 5.5 s, so near the node the index
trails the head by at most one slot. Over the internet it trails by about two
slots, so run `api` near its beacon node and set `max-index-lag` accordingly. Fetch the state as SSZ: JSON is several
times larger and much slower to encode and parse.

**Each index builds its own pubkey map.** Reusing the previous index's map
(the registry only grows and pubkeys never change) was considered and
rejected: published indexes are immutable, so it needs a shared base plus
per-index deltas, and a reorg check before reuse. Half a second per head is
not worth that complexity.

### Deposit gap (the double-deposit check)

**Problem.** A beacon state can miss a deposit even at head.

- **Under Gloas,** block N's payload has its execution requests applied by
  block N+1, and only if block N+1 builds on that payload (the parent is
  "full"). If slot N+1 is missed, the next block applies them. Payload
  envelopes do not change the beacon state, and there is no post-payload
  state root.
- **Reproduced on Hoodi:** the deposit in execution block 4226230 (slot
  4603006's payload) is absent from state 4603006 and present in
  `pending_deposits` at 4603007.
- **Every index also trails head** by the time it takes to fetch and build it
  (about one slot near the node; see [Measured](#the-index-contents)).

**Fix.** Check the deposit logs of the execution blocks the indexed state
does not cover yet, the **gap**, and report a key absent only when the gap
reaches a recent execution head.

1. **Coverage.** Each index records its coverage hash H (see the lookups
   above).
2. **Walk the gap by hash.** Start at the execution node's latest block and
   follow `parentHash` back until reaching H. For each block in the walk,
   fetch the deposit contract's logs with `eth_getLogs` filtered by
   `blockHash` and the contract address, and decode the pubkeys (the same
   decoding as [the deposit indexer](#source)). Walking by hash makes the gap
   reorg-safe: every block in it is an ancestor of the head it was built
   from. Fetch headers as raw JSON, as the deposit indexer does.
   Before walking, look up H's header: its number bounds the walk. If the
   execution node doesn't have H, or H is above the head or more than
   `max-gap-blocks` below it, the gap is invalid without walking. If the
   walk reaches H's height at another block, the gap is invalid too.
   Logs that don't decode fail the refresh rather than being skipped.
3. **Cap the walk** at `max-gap-blocks`. If the walk doesn't reach H within
   the cap, H is not an ancestor of the execution head: a reorg, or the
   execution and beacon nodes disagree, or the execution node is behind. The
   gap is then invalid until the next refresh.
4. **Refresh** on every new index and by polling the execution head every
   `execution-poll`. Under Gloas, a payload arrives partway through a slot
   with no beacon `head` event, so polling is what picks it up. Cache logs
   per block hash, so a refresh fetches only new blocks. The walk is
   normally one or two blocks.
5. **Publish atomically.** A gap snapshot holds the `*Index` it was built
   for, the head's hash, number and timestamp, and the set of gap pubkeys.
   Swap it in with `atomic.Pointer`, like the index. A failed refresh
   keeps the previous snapshot; its head ages until the freshness rule
   trips. The snapshot then drops its index and becomes invalid, or the
   old index would stay in memory for as long as the execution node fails.
   The beacon `Indexer.Changed()` channel triggers the refresh on a
   new index. The deposits handler
   loads the snapshot once and uses its index, so the state and the gap
   always belong together.

**Answer.** A pubkey is **deposited** if it is in the snapshot's index
(`validators`, `pending_deposits` or `builders`) or in the gap pubkeys. It is
**absent** (omitted from a `200`) only if it is in none of them, the gap is
valid, the gap head's timestamp is within `max-gap-age` of the wall
clock, and the snapshot's index is not optimistic. Otherwise the endpoint
returns **503**.

- **Beacon lag no longer decides this endpoint's 503.** A trailing index only
  lengthens the gap. `max-index-lag` still applies to `/readyz`.
- **`execution-url` should be the execution node paired with the
  `beacon-url` node,** so both follow the same chain. A mismatch shows up as
  an invalid gap (503), never as a wrong answer.
- **Optimistic heads count as not fresh.** The state response's
  `execution_optimistic` flag means the beacon node has not verified the
  execution payloads behind that state. Record the flag in each `*Index`.
  Publish the index anyway, so the other endpoints keep serving, but the
  deposits endpoint and `/readyz` return 503 while it is set: they must not
  rely on a branch the execution layer may still reject.
- **Not covered:** transactions still in the mempool. No service can see
  them, and the spec says so.

**Tests.** Use a fake execution node and fake indexes:

- the Hoodi case (a deposit in the uncovered payload is found)
- a missed slot (a gap of two or more blocks)
- an empty Gloas parent (H unchanged while the execution head advances)
- a reorg inside the gap (the walk follows the new branch)
- H not reachable within the cap (503)
- a stale execution head (503)
- an optimistic index (503, while the other endpoints keep serving)
- a confirmed-unknown key (`200` with `data: []`)
- a head change during an index fetch (the gap still pairs with its own index)

## Deposit indexer (deposit-indexer mode)

Built as designed below, in `internal/store`, `internal/deposit`,
`internal/network` and `internal/depositindexer`.

- **Rewind depth.** Only the cursor's own hash is stored, so a reorg deeper
  than `rewind` + `confirmations` (76 blocks by default) would go unnoticed
  below the new cursor. That is past Mainnet finality.
- **Throughput.** Against a Mainnet archive node over the internet
  (December 2026), the backfill ran at about 3,600 blocks/s before the first
  deposits and about 500 blocks/s (150 deposits/s) through the late-2020
  genesis rush, at 3% CPU. It is bound by round trips: sender lookups are
  sequential batches of 200 `eth_getTransactionByHash`. Running several
  batches at once is the obvious speed-up if backfill time matters.

### Purpose

The deposit index serves exactly one endpoint, `validator/eth1/{address}`
(the validators a wallet deposited for, used by Top Up). The sender of a
deposit transaction is not in consensus state, and `DepositEvent` has no
indexed fields to filter on, so we index every event ourselves.

The double-deposit check (`validator/{pubkeys}/deposits`) does **not** use
this index. It is served from the beacon state plus the
[deposit gap](#deposit-gap-the-double-deposit-check) (see
[Decisions](#decisions)).

### Source

- **Contract:** the deposit contract, emitting
  `DepositEvent(bytes pubkey, bytes withdrawal_credentials, bytes amount, bytes signature, bytes index)`.
  None of the fields are indexed. Decode the data with go-ethereum's `abi`
  package and check the lengths: 48, 32, 8, 96 and 8 bytes. `amount` and
  `index` are little-endian. All four of pubkey, withdrawal credentials,
  amount and signature are needed to verify the signature, but only the
  pubkey and the result are stored.
- **Network parameters come from config, checked against a beacon node.**
  No execution RPC method returns the deposit contract. The `network`
  setting selects these presets, kept in
  [`internal/network/presets.json`](internal/network/presets.json) and
  embedded in the binary. Each can be overridden:

  | Parameter | Mainnet | Hoodi |
  |---|---|---|
  | Chain ID | 1 | 560048 |
  | Deposit contract | `0x00000000219ab540356cBB839Cbe05303d7705Fa` | `0x00000000219ab540356cBB839Cbe05303d7705Fa` |
  | Start block | 11052984 (contract deployment) | 0 (contract in genesis) |
  | Genesis fork version | `0x00000000` | `0x10000910` |

  Verify every value against the chain before relying on it. At startup,
  check that the execution node's `eth_chainId` matches the preset, and that
  `deposit_cursor` (if present) has the same chain ID and contract. With
  `beacon-url` set, also check the chain ID, contract and genesis fork
  version against the beacon node, or take them from it when `network` is
  unset. Other networks then need only a `start-block`: a beacon node can't
  report it, and the default of 0 just makes the first scan longer.
- **Sender:** `from` of the transaction that emitted the log. Batch
  `eth_getTransactionByHash` (or `eth_getBlockReceipts`) over JSON-RPC. Read
  `from` from the raw JSON. Note that deposits made through batching
  contracts record the EOA that called the batcher.
- **Block timestamp and hash:** fetch headers as raw JSON
  (`eth_getBlockByNumber(n, false)`). Don't recompute block hashes with
  go-ethereum's header type: a go-ethereum release that lags a fork would
  compute them wrongly.

### Indexing loop

1. Backfill from the cursor, or the start block, to `head − confirmations`
   in ranges of N blocks (configurable, e.g. 2000). Halve the range when the
   node rejects a large `eth_getLogs`, or the lookups of its deposits'
   transactions and blocks, which a rate limit can refuse.
2. For each range: decode the logs, fetch senders and the range's last
   header, and verify each deposit's signature. Keep only the first deposit
   of each (sender, pubkey) within the range, then insert those rows and
   advance the cursor in **one transaction**, using `ON CONFLICT DO NOTHING`.
   That skips pairs already stored from earlier ranges. The cursor update
   is conditional on the cursor the range was built on (block number and
   hash; no row for the first range): if it has moved, the transaction
   writes nothing and the next iteration starts from the stored cursor.
   Rewinds are conditional the same way.
3. Then follow the chain the same way.
4. **Reorgs:** stay `confirmations` blocks behind head (configurable,
   default 12). On every iteration, compare the cursor's stored block hash
   with the canonical hash at that height. If they differ, delete rows above
   `cursor − rewind` (e.g. 64 blocks) and resume from there.
5. **Check each range's branch before committing it.** A range is read with
   several RPC calls (`eth_getLogs` by block number, sender lookups,
   headers), and a reorg between them could pair logs from an orphaned
   branch with a canonical cursor. So, for each range:
   - Fetch the range's last header before `eth_getLogs` and again after all
     the range's other calls. The hash must not change.
   - The range's first block's `parentHash` must equal the cursor's stored
     hash, so the range continues the chain the cursor is on. If not, treat
     it as a reorg below the cursor (step 4).
   - Every log's `blockHash` must equal the canonical hash at its height.
     Fetch the header of each block that has deposits (few per range) and
     compare.

   On any mismatch, discard the range without writing and retry it. The
   cursor then always names a block whose deposits were all read from that
   block's own chain.

### Schema

Decided. This is the first migration, `0001_deposits.sql`.

```sql
-- One row per (sender, pubkey): the sender's first deposit of that pubkey.
-- Later deposits of the same pubkey by the same sender are not stored.
CREATE TABLE deposits (
  block_number    bigint  NOT NULL,
  log_index       integer NOT NULL,
  tx_hash         bytea   NOT NULL CHECK (length(tx_hash) = 32),  -- to trace a row to the chain
  from_address    bytea   NOT NULL CHECK (length(from_address) = 20),
  pubkey          bytea   NOT NULL CHECK (length(pubkey) = 48),
  valid_signature boolean NOT NULL,
  PRIMARY KEY (block_number, log_index),
  -- Keeps only the first deposit: blocks are inserted in ascending order
  -- with ON CONFLICT DO NOTHING.
  CONSTRAINT deposits_sender_pubkey_uq UNIQUE (from_address, pubkey)
);

-- validator/eth1/{address}: the sender's pubkeys in first-deposit order,
-- paginated. Index-only scan; the table itself is never read.
CREATE INDEX deposits_sender_order_idx
  ON deposits (from_address, block_number, log_index)
  INCLUDE (pubkey, valid_signature);

-- Single row: how far the index has been built, and for which chain.
CREATE TABLE deposit_cursor (
  id               boolean     PRIMARY KEY DEFAULT true CHECK (id),
  chain_id         bigint      NOT NULL,
  contract_address bytea       NOT NULL CHECK (length(contract_address) = 20),
  block_number     bigint      NOT NULL,  -- every block up to here is indexed
  block_hash       bytea       NOT NULL CHECK (length(block_hash) = 32),
  block_ts         bigint      NOT NULL,  -- unix seconds, of block_number
  updated_at       timestamptz NOT NULL DEFAULT now()
);
```

Why it looks like this:

- **Freshness needs a cursor.** Most blocks contain no deposits, so
  `max(block_number)` over `deposits` says nothing about how far indexing
  has got. The cursor row records "indexed through block N". Checking it is
  one primary-key lookup.
  - `api` compares `block_ts` with wall-clock time against the maximum lag;
    no row means the index isn't ready (503).
  - `deposit-indexer` compares `block_number` with `head − confirmations`.
  - `chain_id` and `contract_address` are written once. The indexer checks
    them at every startup, so an indexer pointed at the wrong network's
    database refuses to run. `api` checks them on every `eth1/{address}`
    request against the chain and contract its beacon node reports, and
    answers 503 on a mismatch.
- **Only first deposits are stored.** The only reader is `eth1/{address}`:
  one entry per pubkey, ordered by first deposit, with that deposit's
  `valid_signature`. Top-ups and other repeat deposits are never read, so they
  aren't kept.
  - A single sender (e.g. a large staking operator) can have 100k+ pubkeys.
    A page is an index-only range scan of `limit + offset` entries of
    `deposits_sender_order_idx`, however large the sender. Measured on 2M
    synthetic rows with one 200k-deposit sender: 0.13 ms for the first page,
    29 ms at offset 100,000.
- **Keeping the first deposit needs no extra logic.** Ranges are inserted in
  ascending block order with `ON CONFLICT DO NOTHING`, so the
  `(from_address, pubkey)` unique constraint keeps whichever deposit arrived
  first. Within one range, the indexer drops later duplicates itself before
  inserting.
- **Rewinds stay correct.** A reorg rewind deletes every row above some
  block. If it deletes a pair's first deposit, every later deposit of that
  pair is also above the rewind point. Re-indexing from there finds the
  correct first deposit again. Nothing is recomputed.
- **The primary key** gives idempotent re-inserts, the range for rewind
  deletes, and the canonical ordering.

Queries the indexes serve:

```sql
-- Network and freshness (api, every eth1 request; can be cached for a
-- second or two). The indexer reads the same row.
SELECT chain_id, contract_address, block_number, block_hash, block_ts FROM deposit_cursor;

-- validator/eth1/{address}: see "Serving validator/eth1/{address}" below

-- Indexer: insert a range's first deposits      → deposits_sender_pubkey_uq
INSERT INTO deposits (block_number, log_index, tx_hash, from_address, pubkey, valid_signature)
VALUES … ON CONFLICT DO NOTHING;

-- Indexer: reorg rewind                         → primary key
DELETE FROM deposits WHERE block_number > $1;
```

#### Serving `validator/eth1/{address}`

The Top Up page calls this with the connected wallet's address and no
`limit` (so 100), and uses the first 50 pubkeys. Each response item is
`{publickey, validatorindex, valid_signature}`. The handler does this:

1. **Readiness.** Return 503 if no beacon index has been built yet: step 3
   depends on it. The index middleware does this once the operation is in
   `indexOperations`. Then read
   `deposit_cursor`, which could be cached briefly (it isn't yet). If there's no row, the
   schema version is wrong, or `block_ts` is older than the maximum lag,
   return 503. Also return 503 until the beacon node has reported its chain
   ID and deposit contract (`/eth/v1/config/deposit_contract`, retried
   every 5s), and while the cursor's `chain_id` or `contract_address`
   differs from them. Otherwise an api pointed at another network's
   database would serve that network's deposits. The check runs on every
   request, so it also catches a database swapped while the api runs.
2. **One page of pubkeys, with signature validity**, in one index-only scan
   of `deposits_sender_order_idx`:

   ```sql
   -- $1 = address (20 bytes), $2 = limit, $3 = offset
   SELECT pubkey, valid_signature
   FROM deposits
   WHERE from_address = $1
   ORDER BY block_number, log_index
   LIMIT $2 OFFSET $3;
   ```

3. **Validator index**, from memory rather than Postgres: look each pubkey up
   in the `beacon.Index` loaded in step 1 (load it once per request). Use
   `null` when the pubkey isn't there: deposited but not yet processed by the
   beacon chain.
4. **Respond** `200` with the rows in query order. No rows means
   `data: []`: an address that made no deposits, or an offset past the end.

The indexer runs `ANALYZE deposits` once each time it starts and catches
up, so the planner's statistics cover a fresh backfill before autovacuum
gets to it. The table is append-only
apart from rewinds, so autovacuum keeps the visibility map current enough for
index-only scans.

### Migrations

Decided: migrations live in this repository and are applied at startup when
the database is behind.

- **Location and naming:** `internal/store/migrations/NNNN_description.sql`,
  embedded in the binary with `embed.FS`. Forward-only: no down migrations.
  Fix a mistake with a new migration, and never edit one that has been
  merged.
- **Application:** at startup, compare the database's schema version with
  the newest embedded migration.
  - **Behind:** apply the missing migrations in order, each in its own
    transaction.
  - **Up to date:** continue.
  - **Ahead** (an older binary against a newer database, e.g. after a
    rollback): refuse to start.
- **Concurrency:** during a rolling deploy two `deposit-indexer` processes
  can briefly overlap. Hold a Postgres advisory lock while checking and
  applying, so exactly one migrates and the other waits, then finds the
  database up to date. Run one indexer in steady state. The indexing loop
  also holds a session-level advisory lock, so a second indexer waits as a
  standby rather than racing on the cursor.
- **Lock takeover (built):** every index write goes over the session that
  holds the lock (`store.Writer`), so an indexer whose session ended can't
  write after a standby takes over. The session sets `idle_session_timeout`
  (`session-timeout`, default 1m) and pings every quarter of it. If the
  indexer's host vanishes, Postgres ends the silent session and frees the
  lock within the timeout, rather than when TCP keepalives give up (hours by
  default). A failed ping stops the indexer, and its restart waits for the
  lock again. Catching up costs little: 48 hours of Mainnet (14,400 blocks,
  about 700 deposits) takes seconds.
- **Conditional writes (built):** correctness doesn't rest on the lock.
  Every commit and rewind moves the cursor only from the one it read (see
  step 2 above), so a writer that lost the lock, or any second writer,
  can't overwrite newer progress with stale work. The lock only keeps a
  standby from duplicating the active indexer's RPC work.
- **Tooling (decided):** `github.com/pressly/goose/v3`'s `Provider`, reading
  the embedded `embed.FS`, recording versions in goose's own table, with a
  Postgres session locker for the advisory lock.
- **Which process migrates (decided):** only `deposit-indexer`. It is the
  only process with write access to the database. `api` connects with a
  read-only user and checks that the schema version equals its newest
  embedded migration. While it doesn't (the indexer hasn't migrated yet, or
  the database is newer), `api` keeps serving and answers 503 on
  `validator/eth1/{address}`. No other endpoint depends on Postgres, and
  `api` starts while Postgres is unreachable. It checks the version on every
  request to that endpoint, alongside the cursor, so it starts serving once
  the indexer has migrated, without a restart. Each request's queries time
  out after 5s, so an unreachable database answers 503 promptly.

### Signature validity (`valid_signature`)

The frontend doesn't read this field, but the spec requires it on
`validator/eth1/{address}` items.

- **When:** the indexer verifies every deposit as it decodes it, and stores
  the result on the row it keeps: the sender's first deposit of the pubkey.
  The signature itself is not stored.
- **Check:** `bls.Verify(pubkey, signing_root, signature)` with
  `signing_root = hash_tree_root(SigningData{hash_tree_root(DepositMessage{pubkey, withdrawal_credentials, amount}), domain})`
  and `domain = compute_domain(DOMAIN_DEPOSIT = 0x03000000, GENESIS_FORK_VERSION, zero root)`.
- **Genesis fork version:** from the `network` preset or the beacon node
  (see [Source](#source)), overridable in config. Mainnet is `0x00000000`, Hoodi
  `0x10000910`.
- **Library:** `github.com/supranational/blst/bindings/go` (needs cgo) with
  the ciphersuite `BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_`. Treat a
  pubkey or signature that fails to decompress as invalid.
- **Test vectors:** `tests/test_utils/test_ssz.py` in
  `ethereum/staking-deposit-cli` has expected values for
  `compute_deposit_domain` and `compute_signing_root` with fork version
  `0x12121212`. Add a sign-then-verify round trip with a generated key.

### Safety: freshness

Two rules. The frontend shows "check unavailable" or a load error on any
error response, which is safe in both cases.

- **The double-deposit check must never report "not deposited" because our
  data is behind.** A false negative can lead a user to deposit the same key
  twice. `validator/{pubkeys}/deposits` is served from the beacon index plus
  the [deposit gap](#deposit-gap-the-double-deposit-check), so it must return
  **503** when there is no index yet, when the gap is invalid (its walk did
  not reach the index's coverage hash), or when the gap's execution head is
  older than `max-gap-age`. This is the most important 503 in the service.
- **`validator/eth1/{address}` must not silently drop recent deposits.** It
  returns **503** when the deposit cursor's block timestamp is older than a
  configurable maximum lag (e.g. 10 minutes). That includes the whole
  initial backfill. It also returns **503** while the index is for a
  different chain or deposit contract than the beacon node's.

## Endpoint implementation notes

| Endpoint | Source | Notes |
|---|---|---|
| `GET /api/v1/epoch/latest` | beacon index | `{epoch, validatorscount}`. The count is active validators. |
| `GET /api/v1/ethstore/latest` | beacon index | `effective_balances_sum_wei = active effective balance sum (gwei) × 1e9`, as a float64. `apr` from the formula above, with total ETH staked = that sum in ETH. `day = floor((now − genesis_time) / 86400)`. |
| `GET /api/v1/validator/{indexOrPubkey}` | beacon index | Up to 100 indices and pubkeys, mixed. Dedupe, omit unknown, sort by index. Include `name: ""` and `lastattestationslot: 0`. Clamp epochs to `9223372036854775807`. |
| `GET /api/v1/validator/withdrawalCredentials/{x}` | beacon index | 20 bytes: address bucket. 32 bytes: exact credentials. Sorted by index, then `offset`/`limit`. Returns `{publickey, validatorindex}`. |
| `GET /api/v1/validator/{pubkeys}/deposits` | beacon index + deposit gap | One `{publickey}` item per requested pubkey that is a validator, in `pending_deposits`, a builder, or in the gap logs, in request order, deduplicated. Pubkeys found nowhere are omitted. `publickey` must be `0x`-prefixed: the frontend strips the first two characters before comparing. Apply the gap 503 (see [Deposit gap](#deposit-gap-the-double-deposit-check)). |
| `GET /api/v1/validator/eth1/{address}` | Postgres + beacon index | One row per distinct pubkey the address deposited for, ordered by first deposit, paginated. See [Serving `validator/eth1/{address}`](#serving-validatoreth1address) for the query and steps. |

**Every endpoint that reads the beacon index returns `503` while
`Indexer.Current()` is `nil`.** That is all six, including
`validator/eth1/{address}`, which reads it for `validatorindex`. A strict
middleware (`internal/api/index.go`) handles this for every operation listed
in `indexOperations`. It answers 503 without calling the handler, or lets the
handler read the index with `indexFrom(ctx)`, which returns the same index for
the whole request. The index is loaded on the first call, so a handler that
waits for the database calls it afterwards: requests queued for a connection
would otherwise keep a replaced index in memory. It lists the four
beacon-backed operations and `validator/eth1/{address}`. The deposits endpoint loads the gap snapshot instead and uses the index inside it,
and returns 503 under the gap rules (see [Safety: freshness](#safety-freshness)).
Applying an index staleness rule (`max-index-lag`) to the other
beacon-backed endpoints is reasonable but not required.

### Health and readiness

Decided: `api` starts listening immediately. Two operational endpoints sit
beside the API:

| Endpoint | Returns 200 when | Use |
|---|---|---|
| `GET /healthz` | the process is running | liveness checks: restart only if this fails |
| `GET /readyz` | a beacon index has been built, is within `max-index-lag` slots of the wall clock, and is not optimistic | readiness checks: load balancers and rolling deploys route only to ready replicas |

- **`/readyz` returns 503 otherwise,** with a short JSON body saying why
  (e.g. no index yet, index N slots behind). `/healthz` has no failure case:
  if the process can answer, it is alive.
- **`/readyz` does not depend on Postgres.** Only `validator/eth1/{address}`
  uses it, and a database outage must not take the other five endpoints out
  of rotation. That endpoint reports its own 503.
- **Not part of the beaconcha.in contract,** so they are not in
  `openapi.yaml`. Mount them outside the spec-validated router (the
  validation middleware rejects routes the spec doesn't define), or add a
  `Skipper` for them.
- **The beacon node may be down at startup.** `api` keeps running and stays
  not-ready until it can fetch a state, instead of exiting: go-eth2-client's
  `WithAllowDelayedStart`, and the indexer retries reading the spec every
  5s. A spec without `SLOTS_PER_EPOCH` or a slot duration
  (`SLOT_DURATION_MS`, else `SECONDS_PER_SLOT`) is still fatal.
- **Built:** `internal/api/health.go`, mounted beside the API router. The
  body is `{"ready": bool, "reason": "..."}`. An index is optimistic when
  its head event said so, or the state response's metadata does. A later
  head event for the same state root with a different flag (the payload
  was verified) republishes a copy of the index with the new flag, without
  fetching the state again, so `/readyz` doesn't wait for the next block.

## Metrics

Decided: both modes expose Prometheus metrics (`prometheus/client_golang`)
at `/metrics` on `metrics-listen`. That is a separate address from the API,
so metrics are never public. A standby `deposit-indexer` serves its
process metrics while it waits for the lock. The metrics must cover two things: **HTTP
endpoint usage**, and **index age** for both the beacon index and the
deposit index.

**Label rule:** label HTTP metrics by the OpenAPI `operationId` (e.g.
`getValidators`), never by the raw path. Paths contain pubkeys and wallet
addresses. As labels they would make cardinality unbounded and record which
users looked up which wallets. Requests that match no operation use
`operation="unknown"`. The health endpoints use `healthz` and `readyz`.

### api

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `launchpad_http_requests_total` | counter | `operation`, `code` | Requests served, by status code. Shows endpoint usage and the rate of 4xx, 503 and 5xx responses. |
| `launchpad_http_request_duration_seconds` | histogram | `operation` | Latency per endpoint. |
| `launchpad_beacon_index_ready` | gauge | | 1 once the first index is built, otherwise 0. |
| `launchpad_beacon_index_slot` | gauge | | Slot of the current index. |
| `launchpad_beacon_index_age_seconds` | gauge, computed at scrape time | | Now minus the start time of the indexed slot. It keeps rising if updates stop, so it alerts on a stuck beacon node even though no update happens. Absent until the first index. |
| `launchpad_beacon_index_build_seconds` | histogram | `phase` = `fetch`, `build` | Time to fetch the SSZ state and to build the index. |
| `launchpad_beacon_state_fetch_failures_total` | counter | | Failed state fetches or builds (the previous index stays in place). |
| `launchpad_beacon_index_validators` | gauge | | Validators in the current index. |
| `launchpad_deposit_index_age_seconds` | gauge, computed at scrape time | | Now minus the deposit cursor's block timestamp, as `api` sees it. This is the value its 503 rule uses. |
| `launchpad_deposit_gap_valid` | gauge | | 1 when the deposit gap reaches the index's coverage hash, otherwise 0. Also 0 once refreshes have failed for longer than `max-gap-age`. |
| `launchpad_deposit_gap_blocks` | gauge | | Execution blocks in the current deposit gap. |
| `launchpad_execution_rpc_errors_total` | counter | `method` | Failed JSON-RPC calls of the deposit gap. A missing block is not counted. |
| `launchpad_execution_head_age_seconds` | gauge, computed at scrape time | | Now minus the gap head's timestamp. This is the value the deposits endpoint's 503 rule uses. |

### deposit-indexer

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `launchpad_deposit_cursor_block` | gauge | | Last indexed block. |
| `launchpad_deposit_cursor_age_seconds` | gauge, computed at scrape time | | Now minus the cursor block's timestamp. |
| `launchpad_deposit_head_lag_blocks` | gauge | | Execution head minus cursor block. Includes `confirmations`, so it stays at about that value when keeping up. |
| `launchpad_deposits_indexed_total` | counter | | Deposit rows inserted. |
| `launchpad_deposit_reorg_rewinds_total` | counter | | Reorg rewinds performed. |
| `launchpad_execution_rpc_errors_total` | counter | `method` | Failed JSON-RPC calls. |

Suggested alerts:

- `launchpad_beacon_index_age_seconds` above about a minute
- `launchpad_deposit_cursor_age_seconds` above `max-deposit-lag`
- a rising rate of 5xx or 503 responses on `getValidatorDeposits`

### Profiling

With `pprof` set, the metrics listener also serves Go's profiles at
`/debug/pprof/`, so they are never public either. It serves the named
profiles (`heap`, `allocs`, `goroutine` and so on), a CPU `profile` and a
`trace`, but not `cmdline`, which could show a credential passed as a flag.
`pprof` is off by default: profiles expose internals, and a CPU profile or
trace costs CPU while it runs. It refuses to start without `metrics-listen`.

```sh
go tool pprof -http :8000 http://127.0.0.1:9090/debug/pprof/heap
```

The api's memory peaks while a new index is built next to the old one, so
take a heap profile during a rebuild (`launchpad_beacon_index_build_seconds`
shows how long one takes).

## Configuration

`cmd/launchpad-backend/config.go`. Each setting is a flag, a `LAUNCHPAD_*`
environment variable and a key in the YAML file named by `--config`. That is
also the order of priority, falling back to defaults.
[`config.example.yaml`](config.example.yaml) lists every key. Durations
need a unit (`30s`, `2m`) in every source and must be positive. Only a
string is accepted: YAML reads a bare `30` as an integer and `true` as a
boolean, which would otherwise mean 30 and 1 nanoseconds.

To add a setting: add a flag on the subcommand (or a persistent flag on root
if it's shared), add a field with a matching `mapstructure` tag to the
config struct, add it to `config.example.yaml`, and extend `config_test.go`
if the parsing isn't trivial. Viper only finds environment variables for
keys registered as flags, so every setting must be a flag.

### Settings

Decided. Every setting below is implemented (**Existing**).

| Key | Mode | Default | Notes |
|---|---|---|---|
| `config` | both | — | YAML file path. **Existing.** |
| `log-level` | both | `info` | **Existing.** |
| `network` | both | — (required unless `beacon-url` is set) | **Existing.** `mainnet` or `hoodi`. Selects the presets in [Source](#source). No default, so a deployment can't silently run against the wrong network. For `api`, optional: it reads the deposit contract from the beacon node, and refuses to start if `network` is set and disagrees. |
| `metrics-listen` | both | `:9090` | **Existing.** Prometheus `/metrics` address (see [Metrics](#metrics)). Keep it off the public network. Empty disables it. |
| `pprof` | both | `false` | **Existing.** Also serve Go's profiles at `/debug/pprof/` on `metrics-listen` (see [Profiling](#profiling)). |
| `database-url` | both | — (required) | **Existing.** Postgres URL, e.g. `postgres://user:pass@host:5432/launchpad?sslmode=require`. Each mode uses its own database user: read-write for `deposit-indexer`, read-only for `api`. |
| `database-max-conns` | both | `4` for `deposit-indexer`, `2` for `api` | **Existing.** Most connections in the mode's Postgres pool, so a small Postgres isn't overrun. Overrides `pool_max_conns` in `database-url`. The indexer needs at least 2: its lock holds one for the whole run, and migrating and committing need another. Budget across every process on the instance: production runs both networks' indexers and apis on one DigitalOcean `db-s-1vcpu-1gb` cluster, which allows only about 22 user connections, so the sum of `database-max-conns` over all processes, plus room for `psql`, must stay under that. Connect directly, never through a transaction-mode pooler such as DO's PgBouncer pools: the indexer's advisory locks are session-level. |
| `listen` | api | `:8080` | **Existing.** |
| `beacon-url` | both | `api`: `http://localhost:5052`; `deposit-indexer`: none | **Existing.** For `api`, the node it follows, and where both deposit endpoints get the chain ID and deposit contract they serve (retried every 5s until it answers). For `deposit-indexer`, optional: the network's chain ID, deposit contract and genesis fork version are read from it at startup and checked (see [Source](#source)). |
| `state-timeout` | api | `2m` | **Existing.** |
| `beacon-header` | both | none | **Existing.** Extra `"Name: value"` headers for beacon node requests, e.g. an API key. Repeatable; comma-separated in `LAUNCHPAD_BEACON_HEADER`. A credential: errors never quote it and it is never logged. |
| `max-index-lag` | api | `4` | **Existing.** Slots the beacon index may trail the wall clock before `/readyz` returns 503. Set it from measurements near the production node. |
| `max-gap-age` | api | `36s` | **Existing.** How old the deposit gap's execution head may be before the deposits endpoint returns 503. Three slots, so one or two missed slots don't trip it. |
| `max-gap-blocks` | api | `64` | **Existing.** Most execution blocks the deposit gap walk follows before it gives up and marks the gap invalid. |
| `execution-poll` | api | `2s` | **Existing.** How often `api` polls the execution head to refresh the deposit gap. |
| `max-deposit-lag` | api | `10m` | **Existing.** How old the deposit cursor's block may be before `eth1/{address}` returns 503. |
| `cors-origins` | api | `*` | **Existing.** Allowed origins, comma-separated in `LAUNCHPAD_CORS_ORIGINS`. The data is public, so `*` is the default. Every response carries the header, errors included; preflights are answered without reaching the API. |
| `execution-url` | both | — (required) | **Existing.** Execution node JSON-RPC URL (HTTP or WebSocket). For `api`, it feeds the deposit gap and should be the execution node paired with `beacon-url`; the api refuses to start if its chain ID differs from the beacon node's. |
| `confirmations` | deposit-indexer | `12` | **Existing.** Blocks to stay behind head. |
| `execution-header` | both | none | **Existing.** Extra `"Name: value"` headers for the execution node, like `beacon-header`. A credential. |
| `execution-timeout` | deposit-indexer | `30s` | **Existing.** Longest one execution node call, or one batch, may take. A hung node then fails the call instead of stalling the loop while the keepalive holds the lock; a timed-out `eth_getLogs` halves the range like any other error. The api has no per-call timeout: each deposit-gap refresh has its own 15s deadline. |
| `poll-interval` | deposit-indexer | `12s` | **Existing.** Wait when caught up, and after an error. |
| `session-timeout` | deposit-indexer | `1m` | **Existing.** How long Postgres keeps the indexer lock after the indexer goes silent, before a standby can take over. At least `4s`; the indexer pings every quarter of it. |
| `rewind` | deposit-indexer | `64` | **Existing.** Blocks to delete and re-index after a detected reorg. |
| `log-range` | deposit-indexer | `2000` | **Existing.** Blocks per `eth_getLogs` call (halved when reading a range fails). |
| `chain-id`, `deposit-contract`, `start-block`, `genesis-fork-version` | deposit-indexer | from `network` | **Existing.** Overrides for the presets. |

**Credentials:** `beacon-header` and `execution-header` may hold an API key;
set them through `LAUNCHPAD_BEACON_HEADER` and `LAUNCHPAD_EXECUTION_HEADER`.
Beacon and execution requests refuse redirects to another scheme or host,
so any header name is safe for them. The head event stream doesn't use that
client yet (item 9 of [Remaining work](#remaining-work)), so send the beacon
node's key as `Authorization: Bearer …`, which Go drops on a redirect to an
unrelated host. Send the execution node's key as `Authorization: Basic`,
base64 of `launchpad_backend:<key>`: eRPC takes the password as the secret
and ignores the username, and it reads `Authorization: Bearer` as a JWT, not
as a secret key. Don't use custom key headers such as `X-API-Key`.
`database-url` contains the password. Set it through
`LAUNCHPAD_DATABASE_URL` (e.g. from a secret store) rather than a flag, which
shows up in process listings. Never write it to logs: log the host and
database only. pgx also reads the standard `PG*` variables, so a deployment
can leave the password out of the URL and set `PGPASSWORD` instead.

## Repository layout and workflow

```
cmd/launchpad-backend/   main, cobra commands, config loading, mode runners
internal/api/            generated server (api.gen.go), handlers (server.go), validation
internal/beacon/         head follower and in-memory index
internal/deposit/        deposit log decoding, signature verification
internal/depositindexer/ the deposit indexer's follow loop
internal/execution/      execution node JSON-RPC client (both modes)
internal/gap/            the deposit gap (api)
internal/network/        network presets
internal/store/          Postgres, migrations
docs/                    beaconcha.in audit
.github/workflows/       CI and releases
openapi.yaml             API contract (edit this, then go generate)
config.example.yaml      every config key, with defaults
Dockerfile               the image for both modes
docker-compose.example.yaml  a local stack: Postgres, the indexer and the api
```

- **Build and test:** `go build ./...`, `go vet ./...` and
  `go test -race ./...`. Go 1.27 is required; with `GOTOOLCHAIN=auto` (the
  default), Go downloads it.
- **Regenerate the server:** `go generate ./internal/api`.
- **Commits:** small and scoped. Agree the scope of each one before
  starting, and leave the rest as stubs. Keep generated code in the same
  commit as the spec change that produced it.
- **Tests:**
  - Handlers can be tested through `NewHandler` with a fake
    `StrictServerInterface` or a fake `IndexSource` (see
    `internal/api/server_test.go`).
  - The beacon follower is tested against a fake client (see
    `internal/beacon/indexer_test.go`). Avoid `time.Sleep`-based
    assertions where a condition can be polled.

## CI and releases

Decided: GitHub Actions for both, in
[`ethereum/launchpad-backend`](https://github.com/ethereum/launchpad-backend).
Both are built.

### CI (`.github/workflows/ci.yml`)

Runs on every pull request and on pushes to `main`. Every job must pass
before merging. Jobs run on self-hosted runners, which must provide Docker
(for the `test` job's Postgres service container and the image builds) and a
C compiler. CI checks:

| Job | Checks |
|---|---|
| lint | `golangci-lint`, with the version pinned in the workflow and config in `.golangci.yml` (v2 format). Enable the standard set (`errcheck`, `govet`, `ineffassign`, `staticcheck`, `unused`) plus `gosec`, `errorlint`, `bodyclose`, `misspell`, `revive` and `nolintlint` (every `//nolint` names its linter and gives a reason), with `gofmt`/`goimports` as formatters. Exclude `internal/api/api.gen.go`. |
| test | `go test -race ./...`, with a `postgres:17` service container and `LAUNCHPAD_TEST_DATABASE_URL` set, so the store and migration tests run. Those tests skip themselves when it is unset, so `go test` still works locally without Postgres. |
| generated | `go generate ./... && git diff --exit-code`: generated code matches `openapi.yaml`. |
| tidy | `go mod tidy && git diff --exit-code` |
| spec | `npx @redocly/cli@<pinned> lint openapi.yaml` |
| image | Builds the container image without pushing, to catch Dockerfile breakage. |

- **Go version:** from `go.mod` (`actions/setup-go` with `go-version-file`).
- **cgo:** the BLS library needs it, so the runners need a C compiler.
- **Hardening:** pin third-party actions to commit SHAs, and give workflows
  the least `permissions` they need (`contents: read` for CI).
- **CodeQL** runs through GitHub's default setup (Code Security, enabled in
  the repository settings) on pull requests and pushes to `main`. There is
  no CodeQL workflow file: GitHub refuses one alongside the default setup.
- **Dependabot** (`.github/dependabot.yml`) proposes weekly updates for Go
  modules, GitHub Actions and the Dockerfile's base images, grouping minor
  and patch updates. Dependabot alerts and security updates are enabled in
  the repository settings.

### Releases (`.github/workflows/release.yml`)

Pushing a tag `vX.Y.Z` runs the CI checks (`ci.yml` is also a reusable
workflow), then builds and pushes the image to GitHub Container Registry:

- **Image:** `ghcr.io/ethereum/launchpad-backend`.
- **Tags** (via `docker/metadata-action`): `X.Y.Z`, `X.Y`, and `latest` for
  non-prerelease versions, plus `sha-<short>`.
- **Steps:** `docker/setup-buildx-action`, then `docker/login-action` to
  `ghcr.io` with `GITHUB_TOKEN` (the workflow needs `packages: write`), then
  `docker/build-push-action` with provenance and an SBOM.
- **Version stamping:** the tag is passed to the `Dockerfile` as the
  `VERSION` build arg, which sets `-ldflags "-X main.version=…"`.
  `launchpad-backend version` prints it (`dev` for an unstamped build).

### Container image (`Dockerfile`)

- **Multi-stage build.** The builder is `golang:1.27-bookworm`, with
  `CGO_ENABLED=1` (needed for blst).
- **Runtime image:** `gcr.io/distroless/base-debian12:nonroot`. It provides
  the glibc the cgo binary needs, runs as non-root and has no shell.
- **One image for both modes:** `ENTRYPOINT ["/launchpad-backend"]`, with the
  subcommand (`api` or `deposit-indexer`) given as the container's arguments.
- **Platforms:** `linux/amd64` to start with. Whether to add `linux/arm64` is
  open: cgo makes emulated cross-builds slow, so it would need native arm64
  runners.

## Remaining work

Suggested order, one commit (or PR) each:

0. **CI.** Done: `.github/workflows/ci.yml` and `.golangci.yml` (see
   [CI and releases](#ci-and-releases)). Releases: done,
   `.github/workflows/release.yml`.
1. **Index contents.** Done. Still to do: compare statuses with a beacon node's.
2. **Beacon-backed handlers.** Done: `epoch/latest`, `ethstore/latest`
   (APR), `validator/{ids}` and `withdrawalCredentials`, with 503 before the
   first index.
2a. **Deposit gap and the deposits endpoint.** Done: the index fields,
   `internal/execution`, `internal/gap` and `validator/{pubkeys}/deposits`
   with the gap 503, with the tests listed in
   [Deposit gap](#deposit-gap-the-double-deposit-check). Checked live on
   Mainnet and Hoodi, including Hoodi deposits in uncovered blocks.
3. **Postgres and migrations.** Done.
4. **Deposit indexer.** Done, tested with a fake execution node and run on
   Mainnet. Still to do: a run on Hoodi, which runs Gloas.
5. **Signature verification** (`valid_signature`). Done, with real Mainnet
   deposits as test vectors.
6. **`validator/eth1/{address}`** with the cursor freshness and chain 503s. Done.
7. **Operations.** Done:
   - CORS (the browser calls the API directly)
   - `/healthz` and `/readyz` (see [Health and readiness](#health-and-readiness)),
     and starting without a reachable beacon node
   - Prometheus metrics (see [Metrics](#metrics)) and `metrics-listen`
   - the release workflow and ghcr publishing (see [Releases](#releases-githubworkflowsreleaseyml))
   - rate limiting: decided, at Cloudflare (see [Decisions](#decisions))
8. **End-to-end check on Hoodi.** Compare our responses with beaconcha.in's
   for a sample of addresses and pubkeys. Then point a Launchpad build at us
   with `REACT_APP_LAUNCHPAD_API_URL`.
9. **Head events follow redirects with our headers.** Beacon and execution
   requests use a client that refuses redirects to another scheme or host.
   go-eth2-client's event stream builds its own `http.Client`, so the head
   event subscription still follows them. We send the beacon node's key as
   `Authorization: Bearer`, which Go drops on a redirect to an unrelated
   host, but not to a subdomain or to `http://` on the same host; a custom
   header such as `X-API-Key` would be kept on any redirect. Fix it in
   go-eth2-client (for example, use the client from `WithHTTPClient` for
   events too), then upgrade.

## Open questions

- **arm64 images.** Publish `linux/arm64` too? It needs native arm64 runners,
  because cgo makes emulated builds slow.

- **Unknown YAML keys** are ignored silently, because one file can serve
  both modes. Should typos be caught somehow?
- **Top Up status labels.** The status label in the Top Up table shows blank
  for `withdrawal_possible`/`withdrawal_done`. That is a frontend cosmetic
  issue, deliberately out of our scope.
