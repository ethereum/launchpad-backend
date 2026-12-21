# launchpad-backend

A self-hosted backend for the [Staking Launchpad](https://github.com/ethereum/staking-launchpad).
It serves the subset of the beaconcha.in v1 API the Launchpad uses, from a
beacon node, an execution node and Postgres.

> **Status:** early development. Every endpoint works; the end-to-end check
> on Hoodi is still to do. See [DESIGN.md](DESIGN.md).

## Usage

```sh
go build ./cmd/launchpad-backend
./launchpad-backend api --beacon-url http://localhost:5052 \
    --execution-url http://localhost:8545 --database-url postgres://api@localhost:5432/launchpad
./launchpad-backend deposit-indexer --network mainnet \
    --database-url postgres://indexer@localhost:5432/launchpad --execution-url http://localhost:8545
```

Settings come from flags, `LAUNCHPAD_*` environment variables or a YAML file
(`--config`); see [config.example.yaml](config.example.yaml). The API is
described in [openapi.yaml](openapi.yaml). The api serves `/healthz` and
`/readyz`, and both modes serve Prometheus metrics on `:9090`
(`--metrics-listen`), plus Go's profiles at `/debug/pprof/` with `--pprof`.

### Docker

```sh
cp docker-compose.example.yaml docker-compose.yaml
# put BEACON_URL, EL_URL and the three database passwords in .env: see the
# top of the example file. If your nodes need an API key, put RPC_API_KEY
# and RPC_BASIC_AUTH there too and uncomment the *_HEADER lines in
# docker-compose.yaml. For a network other than Mainnet, change the
# indexer's LAUNCHPAD_NETWORK.
docker compose up --build
```

Releases will be published as `ghcr.io/ethereum/launchpad-backend:X.Y.Z`
(none is tagged yet). Pass `api` or `deposit-indexer` as the command.

## Contributing

Read [DESIGN.md](DESIGN.md) and [AGENTS.md](AGENTS.md) first. AGENTS.md holds
the commands and project rules for people and coding agents alike;
`CLAUDE.md` only imports it.

## License

[AGPL-3.0](LICENSE)
