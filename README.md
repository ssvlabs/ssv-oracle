# SSV Oracle

Off-chain oracle that publishes Merkle roots of SSV cluster effective balances to the SSV Network contract.

## Features

- **Event-sourced** - Syncs SSV contract events to SQLite for point-in-time queries
- **Epoch-aligned** - Commits only after beacon chain finalization
- **OpenZeppelin-compatible** - StandardMerkleTree format with deterministic ordering
- **Single binary** - Embedded SQLite database
- **HTTP API** - Query committed data and generate merkle proofs

## Audits

| Auditor | Date | Scope | Report |
|---|---|---|---|
| [Quantstamp](https://quantstamp.com) | May 2026 | Off-chain Go components | [PDF](./audits/quantstamp-ssv-oracle-2026-05-18.pdf) |

## Quick Start

**Prerequisites:** Go 1.25+, Ethereum execution client, Beacon node, funded wallet

```bash
# Setup
cp .env.example .env && cp config.yaml.example config.yaml
# Edit config.yaml with your endpoints and contract addresses

# Run
make fresh      # Fresh start (clears DB)
make fresh-all  # Fresh start with updater
make run        # Oracle only
make run-all    # Oracle + cluster updater
```

**CLI:**
```bash
make build
./ssv-oracle run --config config.yaml                    # Oracle only
./ssv-oracle run --config config.yaml --updater          # With cluster updater
./ssv-oracle run --config config.yaml --fresh            # Clear DB first
./ssv-oracle run --config config.yaml --fresh --updater  # Both
```

For Docker deployment, see the [Deployment Guide](docs/deployment.md).

## How It Works

### Oracle

The oracle is event-driven, reacting to beacon chain finalization:

1. Subscribe to beacon node finalized checkpoint events (SSE)
2. Sync SSV contract events up to the finalized block
3. Fetch validator effective balances from beacon chain
4. Build Merkle tree aggregated by cluster
5. Submit root to SSV Network contract

**Finalization:** When beacon reports `checkpoint.Epoch = N`, epoch `N-1` is fully finalized. The oracle uses this to determine which targets can be committed.

**Finalized block:** the execution block that the checkpoint's beacon block includes. Up to Fulu, that is the block's own execution payload. From Gloas on, a beacon block carries a builder's bid whose payload is revealed later or not at all, so the oracle takes the bid's `parent_block_hash` (the last execution block the chain included before it) and asks the execution node for its number.

### Cluster Updater

Runs alongside the oracle (`--updater` flag) to update individual cluster balances on-chain:

1. Listen for `RootCommitted` events
2. Rebuild Merkle tree from stored balances
3. For each cluster with changed balance, submit proof via `UpdateClusterBalance`

Clusters with unchanged balances are skipped to save gas.

### Gas across the Gloas fork

After the Gloas fork (EIP-7732), each `commitRoot` vote costs roughly 2–3× more gas, and the cost depends on the vote's position within the quorum: a vote estimated as a middle vote can land as the quorum-reaching one, which costs about 70% more than a middle vote (devnet measurement). Set `gas_buffer_percent: 100` so the gas limit covers that case. Nodes require the wallet to hold gas limit × `max_fee_per_gas_gwei` before accepting a transaction, so at 100% buffer a first vote needs about 0.075 ETH available at 100 gwei. With a smaller buffer the transaction can run out of gas; the oracle tries one resend with a fresh estimate, but the commit then lands one transaction later.

## Database

SQLite at `./data/oracle.db`. Reset with `make db-reset`, `make fresh`, or `make fresh-all`.

The database records the chain id but not the contract address. When the SSV contracts change (a redeploy on the same chain), start with a fresh database — set a new `db_path`, or stop the oracle and delete the old file (`make fresh`) — otherwise the oracle keeps the old contract's clusters and computes roots nobody else agrees with.

**Backup:**
```bash
sqlite3 data/oracle.db ".backup data/oracle.db.backup"
```

## API

The oracle exposes an HTTP API for querying committed data and generating merkle proofs.

**Endpoints:**

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/v1/commit` | Latest confirmed commit (`?epoch=N` for specific epoch, `?full=true` for clusters and tree layers) |
| GET | `/api/v1/proof/{clusterId}` | Merkle proof for a cluster (`?epoch=N` for specific epoch) |
| GET | `/` | Tree visualization UI |

Prometheus metrics are exposed at `metrics_address` (default `127.0.0.1:9090`).

**Configuration:**
```yaml
api_address: "127.0.0.1:8080"      # Default: localhost only
metrics_address: "127.0.0.1:9090"  # Default: localhost only
```

To expose externally, use `0.0.0.0:8080` (ensure firewall/proxy protection).

**Example:**
```bash
# Get latest commit
curl http://127.0.0.1:8080/api/v1/commit

# Get merkle proof for a cluster
curl http://127.0.0.1:8080/api/v1/proof/0x1234...

# Open tree visualization
open http://127.0.0.1:8080
```

For detailed API documentation, see the [API Reference](docs/api.md).

## Development

Run `make` to see all available targets.

Set `DEV=true` env for colored console output.

## Troubleshooting

| Issue | Solution |
|-------|----------|
| Database errors | `make fresh` or `make fresh-all` to reset |
| Connection failed | Verify RPC endpoints are accessible |
| Beacon not synced | Wait for `curl <beacon_url>/eth/v1/node/syncing` to show `is_syncing: false` |

