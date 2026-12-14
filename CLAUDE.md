# CLAUDE.md

This file provides guidance to Claude Code when working with this repository.

## Project Overview

`ssv-oracle` is a Go 1.26 oracle client that publishes Merkle roots of SSV cluster effective balances to an onchain oracle contract.

## Development Commands

```bash
make build      # Build
make test       # Test
make lint       # Lint
make vuln       # Vulnerability scan (govulncheck)
make run        # Run oracle
make run-all    # Run oracle with updater
make fresh      # Fresh start (reset DB)
make fresh-all  # Fresh start with updater
make db-reset   # Remove SQLite database files
make clean      # Remove build artifacts and database
```

## Project Structure

```
ssv-oracle/
├── api/                # HTTP API server with merkle tree UI
├── cmd/oracle/         # CLI entry point (cobra)
├── contract/           # Ethereum client & contract interaction
├── eth/                # Ethereum-related packages
│   ├── beacon/         # Beacon chain client (finality, validators)
│   ├── execution/      # Execution layer client (logs, blocks)
│   └── syncer/         # Event syncing & parsing
├── logger/             # Zap-based structured logging
├── merkle/             # OpenZeppelin-compatible Merkle tree
├── observability/      # OTel metrics setup (Prometheus exporter)
├── oracle/             # Main oracle loop
├── storage/            # SQLite storage layer
├── tools/              # Pinned dev tools (govulncheck)
├── txmanager/          # Transaction lifecycle (gas, retries, cancellation)
├── updater/            # Cluster balance updater
├── wallet/             # Transaction signing (env, keystore)
└── data/               # SQLite database files (gitignored)
```

## Key Components

### Ethereum Layer (eth/)
Three sub-packages organized by responsibility:

**eth/beacon/** - Beacon chain client:
- Finalized checkpoint subscription (SSE)
- Execution block of a checkpoint: the block's payload up to Fulu, the bid's `parent_block_hash` (resolved through the execution client) from Gloas on
- Validator effective balance queries

**eth/execution/** - Execution layer client:
- Log fetching with adaptive batch sizing (AIMD algorithm)
- Auto-adjusts batch size based on RPC responses
- Block timestamp queries
- Block number by hash
- Chain ID and finalized block

**eth/syncer/** - Event synchronization:
- Parses SSV contract events
- Applies state changes to storage
- Handles validator added/removed, cluster liquidated/reactivated, etc.

**eth/retry.go** - Shared retry utilities:
- Exponential backoff with jitter
- All errors retry up to max retries

### Storage (storage/)
- SQLite-based persistent storage
- Schema auto-applies on startup via `//go:embed schema.sql`
- Uses WAL mode for better concurrency
- Tracks clusters, validators, sync progress, and oracle commits

### Oracle Loop (oracle/)
Event-driven main loop reacting to beacon chain finalization:
1. Subscribe to finalized checkpoint SSE events (beacon node)
2. On startup, calculate `nextTarget = NextTarget(fullyFinalized)` to determine what we're waiting for
3. On each checkpoint event:
   - If `fullyFinalized < nextTarget`: skip (not yet)
   - If `fullyFinalized > nextTarget`: skip and update `nextTarget` (missed target)
   - If `fullyFinalized == nextTarget`: commit
4. Sync SSV contract events to the checkpoint's reference block
5. Fetch validator effective balances from beacon (finalized state)
6. Build Merkle tree, commit root to contract
7. Update `nextTarget = NextTarget(fullyFinalized)`

**Critical: Beacon finalization semantics**
- `checkpoint.Epoch` = epoch boundary checkpoint (slot = epoch × SLOTS_PER_EPOCH)
- `checkpoint.Epoch - 1` = fully finalized epoch (all slots complete)
- `NextTarget(epoch)` = next scheduled target after epoch
- Only commit when exactly on target (prevents stale data commits)

### Cluster Updater (updater/)
Listens for RootCommitted events and updates cluster balances on-chain:
1. Listen for RootCommitted events from SSV Network contract
2. Rebuild merkle tree from stored cluster balances
3. Validate computed root matches committed root
4. Generate merkle proof for each cluster
5. Call UpdateClusterBalance on contract with proof

### API Server (api/)
Optional HTTP API for querying oracle state:
- `GET /api/v1/commit` - Latest commit (`?epoch=N` for specific epoch, `?full=true` for clusters and tree layers)
- `GET /api/v1/proof/{clusterId}` - Merkle proof for a cluster (`?epoch=N` for specific epoch)
- Embedded UI at `/` for merkle tree visualization
- Prometheus metrics at `metrics_address` (default `127.0.0.1:9090`)

### Merkle Tree (merkle/)
OpenZeppelin StandardMerkleTree-compatible implementation:
- Leaf: `keccak256(keccak256(abi.encode(clusterId, effectiveBalance)))` (double-hashed)
- Sort leaves by leaf hash (not clusterId)
- Duplicate last node if odd count
- Sort siblings before hashing
- Empty tree: `keccak256("")`
- `NewTree`: builds tree and stores layers for proof generation
- `GetProof`: returns sibling hashes from leaf to root

### Commit Schedule (oracle/)
```go
type CommitSchedule []CommitPhase
type CommitPhase struct {
    StartEpoch uint64
    Interval   uint64
}
```
Methods:
- `Validate()` - checks phases are non-empty, sorted, have valid intervals, and are aligned (each phase's StartEpoch must be a valid target of the previous phase)
- `PhaseAt(epoch)` - returns active phase for given epoch
- `NextTarget(epoch)` - returns next target after epoch

### Cluster ID (eth/syncer)
```go
keccak256(abi.encodePacked(owner, uint256(op1), uint256(op2), ...))
```
- Operator IDs sorted ascending
- Each operator ID is 32-byte uint256

## Database (SQLite)

Single-file database at `./data/oracle.db` with WAL mode enabled.

### Key Tables
- `sync_progress` - Chain ID and last synced block
- `contract_events` - Raw SSV events (append-only, indexed by cluster_id)
- `clusters` - Current cluster state (kept even when validator_count = 0)
- `validators` - Validator membership (cascade delete with cluster)
- `oracle_commits` - Commit history with cluster balances for merkle reconstruction

### Database Files
- `oracle.db` - Main database file
- `oracle.db-wal` - Write-ahead log (WAL mode)
- `oracle.db-shm` - Shared memory file (WAL mode)

### Backup
```bash
# When DB is idle
cp data/oracle.db data/oracle.db.backup

# Online backup
sqlite3 data/oracle.db ".backup data/oracle.db.backup"
```

## Configuration

```yaml
log_level: "info"                     # debug, info, warn, error
eth_rpc: "http://localhost:8545"      # Execution layer RPC (HTTP)
eth_ws_rpc: "ws://localhost:8546"     # Execution layer WebSocket (for updater)
beacon_url: "http://localhost:5052"   # Beacon node URL
mev_rpcs: "https://rpc.flashbots.net/fast,https://rpc.titanbuilder.xyz"  # MEV protection (optional)
ssv_contract: "0x..."                 # SSV Network contract (includes oracle functionality)
ssv_views_contract: "0x..."           # Required for --updater (SSV Network Views contract)
db_path: "./data/oracle.db"           # SQLite database path
api_address: "127.0.0.1:8080"         # API server address (default)
metrics_address: "127.0.0.1:9090"     # Metrics server address (default, separate from API)
max_sync_batch_size: 10000            # Max blocks per eth_getLogs request (default: 10000)
```

- Chain ID is auto-detected from RPC
- Batch size auto-adjusts: halves on RPC errors (block range, rate limit, timeout), grows on success
- `eth_ws_rpc` is required when running with `--updater` (event subscriptions need WebSocket)
- `ssv_views_contract` is required when running with `--updater` (for getBalance view call)
- `mev_rpcs` is optional; only used with `--updater`

### Wallet Configuration

The oracle supports multiple signing backends via the `wallet` config section:

```yaml
wallet:
  type: "env"                        # "env" or "keystore"
  private_key_env: "PRIVATE_KEY"     # For type: env

  # For type: keystore
  # keystore_path: "/path/to/keystore.json"
  # password_env: "KEYSTORE_PASSWORD"  # Password from env var
  # password_file: "/path/to/password.txt"  # Or password from file
```

**Signer Types:**
- `env`: Read private key from environment variable (simple, for development)
- `keystore`: Use encrypted keystore file with password (recommended for production)

### Transaction Policy (txmanager/)

Automatic transaction management with gas bumping, retries, and cancellation:

```yaml
tx_policy:
  gas_buffer_percent: 20        # Extra % added to gas estimates (0-100)
  max_fee_per_gas_gwei: 420     # Hard cap on gas price (in Gwei)
  pending_timeout_blocks: 10    # Blocks before bumping gas on pending tx
  gas_bump_percent: 10          # Gas price bump per attempt (min 10%)
  max_attempts: 3               # Total submission attempts
  retry_delay: 5s               # Delay after RPC error before retry
```

**Lifecycle:** estimate gas → submit tx → monitor blocks → bump if stuck → cancel if max reached

### MEV Protection (txmanager/)

Optional MEV-protected transaction submission for updater transactions:

```yaml
mev_rpcs: "https://rpc.flashbots.net/fast,https://rpc.titanbuilder.xyz"
```

**Behavior:**
- Only applies to `UpdateClusterBalance` (permissionless, frontrun-vulnerable)
- `CommitRoot` uses `eth_rpc` directly (permissioned, no MEV risk)
- Broadcasts to all MEV RPCs in parallel for faster inclusion
- Falls back to `eth_rpc` if all MEV RPCs reject
- After `pending_timeout_blocks`, switches to `eth_rpc` with gas bumping
- Minimum 1 gwei tip enforced for MEV RPC compatibility
- Mutex serializes all tx sends to prevent nonce collisions

## Observability

Prometheus metrics via OpenTelemetry SDK. Exposed at `metrics_address` (default `127.0.0.1:9090`).

### Architecture
- `observability/` — OTel provider setup with Prometheus exporter (`Setup()` called once at startup)
- Per-package `observability.go` files define metrics and recording helpers
- Business logic files stay free of OTel imports — they call domain helpers like `recordCommit(ctx, outcome)`
- Dot-delimited OTel instrument names (e.g. `ssv.oracle.commit`) auto-converted to underscores by Prometheus exporter

### Metrics

| Prometheus Name | Type | Labels | Package | Description |
|----------------|------|--------|---------|-------------|
| `ssv_oracle_commit_total` | counter | `outcome` | oracle | Commit cycle outcomes (success, missed, error, reverted, already_committed, conflict) |
| `ssv_oracle_next_target_epoch` | gauge | — | oracle | Next scheduled commit target epoch |
| `ssv_oracle_cluster_count` | gauge | — | oracle | Clusters in latest merkle tree |
| `ssv_oracle_validator_count` | gauge | — | oracle | Active validators at last commit |
| `ssv_oracle_total_effective_balance` | gauge | — | oracle | Total effective balance across all clusters (ETH) |
| `ssv_oracle_tx_total` | counter | `outcome` | txmanager | Transaction submissions (success, reverted, cancelled, error) |
| `ssv_oracle_syncer_last_block` | gauge | — | syncer | Last synced block number |
| `ssv_oracle_updater_clusters_total` | counter | `outcome` | updater | Cluster update results (updated, skipped, failed) |
