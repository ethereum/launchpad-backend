# Staking Launchpad: beaconcha.in dependency audit

Source: `~/staking-launchpad` at commit `34f908a`. All paths below are relative to that repo.

## How requests are made

Every call is a `GET` built by `src/utils/getBeaconchainV1ApiUrl.ts`:

- **Dev (`IS_DEV`)**: calls `${BEACONCHAIN_URL}/api/v1/<path>?<query>` directly, with no key.
- **Prod**: calls `/.netlify/functions/beaconchain-api?path=<path>&url=<BEACONCHAIN_URL>&<query>`.
  `netlify/functions/beaconchain-api.js` adds `Authorization: Bearer $BEACONCHAIN_API_KEY` and forwards the request.

`BEACONCHAIN_URL` (`src/utils/envVars.ts:14`) defaults to `https://<network>.beaconcha.in`. It can be overridden with `REACT_APP_BEACONCHAIN_URL`, but only on non-Infura testnets.
**The same variable is also the base for block-explorer links** (`/validator/<pubkey>`, `/validators/deposits?q=<addr>`, the landing-page link). The new API needs its own variable, or those links break.

### Status codes the proxy adds (prod only)

| Status | Body | When |
|---|---|---|
| 400 | `{"error":"Missing path parameter"}` / `Missing url parameter` / `Invalid url parameter` | malformed proxy call |
| 403 | `{"error":"url not allowed"}` | host is not `*.beaconcha.in` or the configured URL |
| upstream status | upstream JSON body, re-serialized | upstream answered (2xx) |
| upstream status, or 500 | `{"error":"Failed to fetch from Beaconchain API","message":"..."}` | upstream non-2xx or network error |

### Response envelope

beaconcha.in returns `{"status":"OK","data":<T>}`. **`data` is an object when there is one result and an array when there are several.** Every caller except the deposits check normalizes this with `Array.isArray(data) ? data : [data]`. A new API can always return an array; all callers accept that, and the credential checker reads `data[0]` when `data.length` is truthy.

### Error handling, overall

**No caller branches on a specific HTTP status code.** Every failure is either "non-2xx means error" or "a thrown exception, including a TypeError on a malformed body, means error". The status codes matter only as 2xx versus everything else. The body shape on success is what matters.

---

## Endpoints

### 1. `GET /api/v1/epoch/latest`: total validator count

- Caller: `src/utils/fetchTotalValidators.ts`, through `src/hooks/useBeaconchainData.tsx` (Landing page, Congratulations page).
- Client: axios, which rejects on any non-2xx.
- Fields read: `data.validatorscount` (number).
- Errors: any rejection, or a 2xx other than 200, results in `totalValidators: 0` and status 500, and the NetworkStatus widget shows its error state.

### 2. `GET /api/v1/ethstore/latest`: total ETH staked and APR

- Caller: `src/utils/fetchTotalStakeAndAPR.ts`, through the same hook.
- Client: axios.
- Fields read:
  - `data.effective_balances_sum_wei` (number, **wei**). The client computes `amountEth = round(wei * 1e-18 + ETH_DEPOSIT_OFFSET)`.
  - `data.apr` (number, **a fraction**: `0.031` is shown as `3.10%` via `Intl.NumberFormat` with `style: 'percent'`).
- Errors: same as #1. A failure in either endpoint flips the whole widget to error.

### 3. `GET /api/v1/validator/{indexOrPubkey[,indexOrPubkey...]}`: validator details

Three callers:

| Caller | Input | Batch size | Client | Error detection |
|---|---|---|---|---|
| `src/components/WithdrawalCredentials.tsx:288` (credential checker) | one **validator index** (digits only) | 1 | fetch, **no `response.ok` check** | exception only: JSON parse fails, or `data` is null so `.withdrawalcredentials` throws, or `withdrawalcredentials` is undefined so `.startsWith` throws |
| `src/pages/TopUp/index.tsx:131` | `0x` pubkeys taken from endpoint #5 | **≤ 50** (the rest are silently dropped) | fetch, no `ok` check | exception results in `validatorLoadError`. **An empty array** results in `showDepositVerificationWarning` (deposited but not on the beacon chain yet) |
| `src/pages/Actions/utils.ts:178` `fetchValidatorsByPubkeys` | `0x` pubkeys taken from endpoint #6 | **≤ 100** (`MAX_QUERY_LIMIT`) | fetch, checks `response.ok` | non-ok or exception returns `null`, which is a load error on the first page |

Notes:
- Actions puts up to 100 pubkeys in the URL path, about 9.8 KB. The new server and any proxy must accept URLs that long, or the endpoint should also accept POST.
- Actions waits 1 s between #6 and #3 because of beaconcha.in's rate limit (`src/pages/Actions/index.tsx:221`). That wait can be removed.
- Actions refreshes the selected validator every 30 s (a single pubkey).

Response item (`BeaconChainValidator`, `src/pages/TopUp/types.ts`). Fields actually read:

| Field | Type | Units / format | Used for |
|---|---|---|---|
| `validatorindex` | number | | display, consolidation/exit/withdraw requests |
| `pubkey` | string | `0x`-prefixed hex | identity, explorer links, sent back to #3 on refresh |
| `withdrawalcredentials` | string | `0x`-prefixed, lowercase 32-byte hex | type is `+wc.slice(0,4)`, so `"0x01"` becomes `1`; address match is `wc.slice(4)` / `substring(4)` |
| `balance` | number | **gwei** | display, `> 0` checks |
| `effectivebalance` | number | **gwei** | max-EB checks, display |
| `activationepoch` | number | epoch | "nascent" check (`+ SHARD_COMMITTEE_PERIOD`), display |
| `exitepoch` | number | epoch, far-future means not exiting | `BigNumber(exitepoch) < 2^63-1` means "exit set"; `epochToDate` |
| `slashed` | boolean | | TopUp table |
| `status` | string | see below | many UI branches |

Typed but never read: `activationeligibilityepoch`, `withdrawableepoch`, `lastattestationslot`, `name`.

**`exitepoch` far-future value:** the client treats "exit set" as `exitepoch < 2^63 - 1`. The beacon API's `FAR_FUTURE_EPOCH` is `2^64 - 1`. Sent as a JSON number it parses to `1.8446744073709552e19`, which still passes the check. Sending it as a string also works, because it goes through BigNumber. `epochToDate` is only called after the check.

**`status` values the frontend compares against:**

- beaconcha.in style: `pending`, `active_online`, `active_offline`, `exiting_online`, `exiting_offline`, `slashing`, `slashed`, `exiting`, `exited`
- beacon-API / Dora style: `pending_initialized`, `pending_queued`, `active_ongoing`, `active_exiting`, `active_slashed`, `exited_unslashed`, `exited_slashed`, `withdrawal_possible`, `withdrawal_done`
- Substring checks: `includes('exit')` and `includes('slash')` (ValidatorSelector, ValidatorDetails colors), `includes('active')`

The UI already handles the standard beacon-API statuses, and `PushConsolidation.tsx:159` says so explicitly ("Handle both dora and beaconcha.in status'"). **The new backend can return the beacon node's status strings unchanged.** One frontend gap: `TopUp/components/ValidatorTable.tsx:203` blocks top-ups only for the exact strings `'slashed'` and `'exited'`. With beacon-API statuses, `exited_*` and `withdrawal_*` validators would wrongly look eligible. This is a one-line frontend fix.

### 4. `GET /api/v1/validator/{pubkey[,pubkey...]}/deposits`: double-deposit check

- Caller: `src/pages/UploadValidator/validateDepositKey.ts:102`, through `UploadValidator/index.tsx:283`.
- Input: every pubkey in the uploaded deposit file, **with no `0x` prefix** (deposit-file format). There is no batch cap, so a large file can produce a very long URL.
- Client: axios.
- Success contract: **`status === "OK"` and `data` truthy**. An empty array counts as truthy, so it means "no deposits".
- Fields read: `data[].publickey` only. It must be **`0x`-prefixed**, because the client strips the first two characters before comparing with the file's pubkeys.
- Typed but unread: `amount`, `block_number`, `block_ts`, `from_address`, `merkletree_index`, `removed`, `signature`, `tx_hash`, `tx_index`, `tx_input`, `valid_signature`, `withdrawal_credentials`.
- Errors: a non-2xx, a missing `data` or a `status` other than `"OK"` throws, which dispatches `BeaconChainStatus.DOWN`. The UI then warns that the double-deposit check could not be performed.
- Per key: a key in the response becomes `ALREADY_DEPOSITED`; otherwise it becomes `READY_FOR_DEPOSIT`.

### 5. `GET /api/v1/validator/eth1/{address}`: validators deposited from a wallet (TopUp)

- Caller: `src/pages/TopUp/index.tsx:103`. `address` is the connected account (checksummed, as web3-react returns it).
- Client: fetch, no `ok` check, no pagination params sent.
- Fields read: `data[].publickey` (`0x` hex). These are passed to #3, and only the first 50 are used.
- Unread: `validatorindex`, `valid_signature`.
- Results: empty array means "no validators"; exception means `validatorLoadError`. A non-2xx body with no `data` becomes `[undefined]`, then a TypeError, then an error. That path works only by accident.

### 6. `GET /api/v1/validator/withdrawalCredentials/{address}?limit=&offset=`: validators withdrawing to a wallet (Actions)

- Caller: `src/pages/Actions/index.tsx:114`.
- Query: `limit` = `MAX_QUERY_LIMIT` (env, default **100**), `offset` = 0, 100, 200, …
- Client: fetch, checks `response.ok`.
- Fields read: `data[].publickey` (`0x` hex). These go to #3.
- Pagination: there is no total and no cursor. The client assumes more pages exist while `validators.length === offset + limit` and shows a "load more" button.
- Errors: non-ok or exception returns `null`, which is a load error on the first page and silently stops on later pages. An empty array means "no validators".
- Address matching: beaconcha.in matches 0x01 and 0x02 credentials whose last 20 bytes equal the address. The frontend then compares `wc.slice(4)` between validators, so matching must be case-insensitive.

---

## Implications for the OpenAPI spec

1. **Wire-compatible or new shape.** If the new API keeps the beaconcha.in v1 paths, the `{status, data}` envelope and the field names, the only frontend change is the base-URL variable. A cleaner API (always arrays, beacon-API field names, a single `/validators?pubkeys=` endpoint, `/validators?withdrawal_address=` with a cursor) would need small frontend edits in about 6 files. I recommend the wire-compatible version for the first cut, with `data` always an array.
2. Every response must be JSON. Errors should be non-2xx with a JSON body. The frontend ignores the body, but keep it consistent: for example `{"status":"ERROR: ...","data":null}`.
3. Accept pubkeys with or without `0x` (#4 sends none, #3 sends `0x`). Always return them `0x`-prefixed and lowercase.
4. #3 must accept both indices and pubkeys, mixed in one comma-separated list. Unknown keys are omitted, and the response is `200` with `[]`, not `404`, because TopUp depends on getting an empty array.
5. Balances in gwei and stake in wei, as JSON numbers (the frontend does arithmetic on them directly). APR as a fraction.
6. Batch limits to state in the spec: #3 at 100 pubkeys, and #4 needs a stated maximum, because the frontend currently sends an unbounded batch. Consider adding POST variants for long lists.
7. CORS: in dev the browser calls the API directly, so the API needs `Access-Control-Allow-Origin`. In prod the Netlify proxy can be removed, since no key is needed, or pointed at the new host. The proxy's host allowlist would need updating.
8. #5 cannot be built from consensus state (the sender address is only in execution-layer logs), which matches the peer's indexing note. #6 can be built from a snapshot of the validator set.
