# launchpad-backend

A Go service that replaces the Staking Launchpad's beaconcha.in dependency
with a wire-compatible API.

**Read [DESIGN.md](DESIGN.md) before making changes.** It covers the
architecture, the decisions and their reasons (don't reverse one without
asking), the design for the parts not yet built, and the remaining work in
order. [docs/beaconchain-audit.md](docs/beaconchain-audit.md) records how
the frontend consumes every field. When compatibility is in question, it
decides.

## Commands

```sh
go build ./...
go vet ./...
go test -race ./...
# store tests need Postgres, e.g. `docker compose up -d postgres`:
LAUNCHPAD_TEST_DATABASE_URL=postgres://postgres:$POSTGRES_PASSWORD@localhost:5432/postgres?sslmode=disable go test -race ./internal/store
golangci-lint run                   # config in .golangci.yml; CI pins v2.16.0
go generate ./internal/api          # after any change to openapi.yaml
npx @redocly/cli lint openapi.yaml  # spec must stay lint-clean
```

Go 1.27 is required. With `GOTOOLCHAIN=auto` (the default), Go downloads it.

## Rules

- **Spec first.** Change `openapi.yaml`, regenerate, then update the
  handlers. Never edit `internal/api/api.gen.go` by hand. Commit generated
  code together with the spec change that produced it.
- **Keep beaconcha.in compatibility:**
  - paths, the `{status, data}` envelope and field names
  - arrays for list endpoints
  - `200` with `[]` for unknown keys, never `404`
  - `0x`-prefixed lowercase hex in responses
- **Input validation belongs in the spec.** The request-validation
  middleware enforces patterns, limits and ranges, so handlers don't
  re-check them.
- **Postgres stores only the deposit-log index.** Beacon-derived data lives
  in the in-memory `beacon.Index`, which is rebuilt on every head and swapped
  in atomically. Never mutate a published `Index`.
- **Only `deposit-indexer` writes to Postgres,** including applying
  migrations (goose, at startup). `api` uses a read-only user and must never
  issue writes or DDL.
- **Migrations are forward-only.** They live in `internal/store/migrations/`
  as numbered SQL files embedded in the binary. Never edit a merged
  migration; add a new one. Keep the schema section of DESIGN.md in step.
- **Every endpoint that reads the beacon index returns 503 until the first
  index is built.** The index middleware (`internal/api/index.go`) does this:
  add the operation to `indexOperations` and read the index with
  `indexFrom(ctx)`, after any wait such as a database query. Never call
  `Current()` in a handler, so one request always sees one `*Index`.
- **The double-deposit check (`validator/{pubkeys}/deposits`) must return
  503 unless it has checked every execution block up to a recent execution
  head.** It is served from the beacon state (`validators`,
  `pending_deposits`, `builders`) plus the deposit logs of the execution
  blocks the state doesn't cover yet (the deposit gap in DESIGN.md), never
  from Postgres. Missing or stale data could tell a user a key was never
  deposited, and they could deposit it twice. `validator/eth1/{address}`
  returns 503 while the deposit cursor is behind.
- **CI must pass:** golangci-lint, `go test -race`, generated code matching
  the spec, `go mod tidy`, and the spec lint. Run `golangci-lint run` and the
  tests before pushing. Don't silence a linter without a comment explaining
  why.
- **Metrics are labelled by OpenAPI `operationId`, never by URL path.** Paths
  contain wallet addresses and pubkeys.
- **Never log `database-url` or other credentials.**
- **Every setting is a cobra flag.** Viper derives the `LAUNCHPAD_*`
  environment variable and the YAML key from it. Add new keys to
  `config.example.yaml`.
- **Small, scoped commits.** Agree each change's scope with the user before
  writing code, and leave unscoped parts as stubs.
- **Tests:** use fakes for the beacon client and the handler interfaces, as
  the existing tests do. Poll conditions rather than sleeping.
