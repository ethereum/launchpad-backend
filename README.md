# launchpad-backend

A self-hosted backend for the [Staking Launchpad](https://github.com/ethereum/staking-launchpad).
It serves the subset of the beaconcha.in v1 API the Launchpad uses, from a
beacon node, an execution node and Postgres.

> **Status:** early development. Endpoints are stubs. See [DESIGN.md](DESIGN.md).

## Usage

```sh
go build ./cmd/launchpad-backend
./launchpad-backend api --beacon-url http://localhost:5052
./launchpad-backend deposit-indexer   # not implemented yet
```

Settings come from flags, `LAUNCHPAD_*` environment variables or a YAML file
(`--config`); see [config.example.yaml](config.example.yaml). The API is
described in [openapi.yaml](openapi.yaml).

### Docker

```sh
cp docker-compose.example.yaml docker-compose.yaml
# put BEACON_URL in .env; if your node needs an API key, put RPC_API_KEY
# there too and uncomment LAUNCHPAD_BEACON_HEADER in docker-compose.yaml
docker compose up --build
```

## Contributing

Read [DESIGN.md](DESIGN.md) and [CLAUDE.md](CLAUDE.md) first.

## License

[AGPL-3.0](LICENSE)
