# bitcoin-infrastructure

Go library for Bitcoin support in Skyline. It does for Bitcoin what `cardano-infrastructure` and
`solana-infrastructure` do for their chains: it follows the chain, holds keys and builds, signs and
sends transactions for the bridge components (`apex-bridge`) and the bridge web services (`apex-web`).

Module: `github.com/Ethernal-Tech/bitcoin-infrastructure`, Go 1.27.3.

## Package layout

| Package | Content |
|---|---|
| `common/` | Shared helpers: network parameters for mainnet, testnet4, signet and regtest (`ParseNetwork`, `Network.Params`); `ExecuteWithRetry` from `cardano-infrastructure`; rate limiting for third-party HTTP APIs (`NewRateLimitedHTTPClient`, per-method limits with 429 cool-down in `MutexRPCClient` / `WithRPCLimits`). |
| `indexer/` | Follows the chain over bitcoind JSON-RPC: `BlockSyncer` (polls `getbestblockhash`, optional ZMQ `hashblock` trigger) feeds `BlockIndexer`, which keeps a confirmation queue (a block is stored at `ConfirmationBlockCount` confirmations, default 6), reorg handling (a reorg inside the queue only trims it; a deeper one is fatal by default or reverts the confirmed view), the UTXO set of the addresses of interest (queryable as of any confirmed height), and an outbox of confirmed transactions. Per-block feerate statistics for the confirmed blocks and a head view above them (fee statistics only), and `FeeRateSource`, the deterministic base fee rate (see the fee statistics notes). |
| `indexer/db/bbolt` | bbolt storage for the indexer (`NewDatabase`); the bucket layout and the read API (`indexer.StorageHandler`) are documented in the package. |
| `wallet/` | BIP340 keys and the two-key `Wallet` (payment and fee) kept in a `secrets` manager, k-of-n `multi_a` Taproot scripts with the NUMS internal key, bech32m addresses for every network, BIP341 script-path sighash and signing, proof of possession. `Batch` with its compact record codec (`EncodeBatch` / `DecodeBatch`: unsigned `b`, per-input amounts and groups, both scripts, optional `cancel_b`), `BitcoinKeyWitness` (per-input signatures of one key), `CreateTxWitness` (a validator signs every input it controls) and `AssembleTxWitnesses` / `AssembleCancelWitnesses` (the relayer verifies each signature and builds the `multi_a` witness stacks). |
| `sendtx/` | The SKY v1 deposit note (`OP_RETURN` with destination chain, receiver and fees) and its strict codec, `ParseDeposit` (the oracle's deposit validation: one bridge output, one SKY output, bridged amount, refund script), `CreateBridgingTx` / `CreateFundTx` (unsigned PSBT for the user's wallet) and `CreateSendTx` (generic transfer for e2e funding). `CreateRunesBridgingTx` is the deposit of a rune; pass UTXOs with runes or inscriptions in `ExcludedUtxos` of a bitcoin deposit. |
| `provider/` | `ITxProvider` (UTXOs, tip, fee estimate in sat/vB, broadcast, transaction, transaction status) with two backends: `BitcoindClient` (JSON-RPC to an own node or hosted provider: the indexer and relayer calls incl. `getblock` verbosity 3, `testmempoolaccept` and `submitpackage`; UTXOs through `scantxoutset`) and `EsploraClient` (Esplora/mempool REST for the website). Retries through `common.ExecuteWithRetry`; typed errors (`ErrAlreadyKnown`, `ErrAlreadyInChain`, `ErrMissingInputs`, ...). |
| `txbuilder/` | Unsigned transaction construction: input selection (largest first), outputs, change with explicit dust handling, fee from the estimated signed size and a sat/vB rate (`Build`, the deposit and generic transfer builder). The deterministic payout builders return byte-identical results for the same inputs on every validator: `BuildBatch` (the TRUC payout batch `b` and its pre-signed, time-locked `cancel_b` as one `wallet.Batch`: receivers aggregated per script and sorted, bridging change (never a remainder below dust: the bridging address loses exactly the receivers plus the fee receivers), one fee change, P2A anchor of 240 sat, `SKYB` tag; fee `ceil(exact vsize x base rate x 1.20)` in integer sat/kvB paid only from the fee inputs, which are added up to `MaxFeeUtxoCount` until they cover `b` and `cancel_b`, else `ErrFeePoolInsufficient`; Cardano-style greedy coin selection with consolidation padding, an effective value check and the computed TRUC input cap `MaxInputsPerBatch`), `BuildCancel` (`cancel_b`: b's fee inputs back to the fee address, enters the mempool once the tip reaches the signing height + `CancelAfterBlocks` (6) and is mined one block later at the earliest, fee `max(ceil(1.75 x base x vsize), min relay fee x vsize, fee(b) + ceil(incremental x vsize))`, `SKYC` tag), `ValidateOutput` (the standardness and dust rule of every receiver: P2PKH, P2SH, P2WPKH, P2WSH, P2TR or a future witness version, at or above 546 / 540 / 294 / 330 / 330 sat; the oracle reuses it), `BuildChild` (the relayer's CPFP boost through the P2A anchor, at most 1,000 vB, to a target package feerate, with a fee cap, sibling eviction and package replacement fees; `ReplacedFee` adds up b and all its mempool descendants for the cancel package) and `NewPackage` (parent and child for `submitpackage`). `BatchParams.Runes` adds payouts of the bridged rune; `CheckRuneAllocation` is what a validator runs on such a batch before signing. |
| `runes/` | The Runes protocol with the code of `ord` as the reference: runestones (`Decipher` returns the runestone or the cenotaph of a transaction, `Runestone.Script` / `OutputSize` encode one), rune ids and names, and `Simulate`, which returns the runes each output of a transaction receives and those it burns, given the runes of its inputs. Whether an etching or a mint succeeds depends on the chain, so the caller passes that in (`ChainEffects`). |
| `etching/`, `cmd/etch` | Creates the bridged rune once: a commit to its name, then the reveal with the whole supply at the bridging address. `Check` runs the rules of `ord` on the finished reveal. The usage of the command is in `cmd/etch/main.go`; it sends nothing without `-broadcast`. |
| `cmd/provider-check` | Checks whether a node or a hosted provider can serve a validator or the relayer. |
| `cmd/` | Command-line tools. |
| `testutil/regtest` | Integration test helper: start, attach to and stop a regtest bitcoind, mine blocks, fund addresses. |
| `gorules/` | ruleguard rules run by the linter (no `0777` file modes, no `panic`, `time.Now()` must be UTC). |

### SKY deposit note (v1)

The note is one `OP_RETURN <minimal push>` output: a direct push up to 75 bytes, `OP_PUSHDATA1`
for 76 to 80. Fields in this order, no padding:

| Size | Field |
|---|---|
| 3 | magic `0x534B59` ("SKY") |
| 1 | version, 1 |
| 1 | type: 1 bridge, 2 fund (hot wallet increment) |
| 1 | destination chain id (uint8, the numbering of the bridge contracts) |
| 1 | receiver encoding: 0 raw 20 B (EVM), 1 raw 32 B (Solana), 2 Cardano raw address |
| 1 (encoding 2 only) | receiver length, 1..57 |
| 20, 32 or n | receiver bytes |
| 1-5 | bridging fee in satoshis, CompactSize |
| 1-5 | operation fee in satoshis, CompactSize |

Each fee is at most 2^32-1 sats, so a fee takes at most 5 bytes and the longest note (Cardano base
address) is 75 bytes. The decoder rejects trailing bytes, unknown version, type or encoding, wrong
receiver lengths, non-canonical CompactSize, fees above the cap, and any script that is not exactly
`OP_RETURN` plus one minimal push. A deposit with several SKY outputs, or none, is rejected by `ParseDeposit`; every
`OP_RETURN` that contains the magic anywhere counts as a SKY output, and fees that leave nothing to
bridge are refused. The bridged amount is `V - bridgingFee - operationFee`, `V` being the
value of the one output to the bridge address.

### Payout builder notes

`txbuilder.BuildBatch(BatchParams)` returns a `*wallet.Batch` that passes `Batch.Validate`. Fee rates are
integers in sat/kvB; every fee is rounded up in integer arithmetic.

| Field | Default | Meaning |
|---|---|---|
| `BaseFeeRate` | required, 1 to `MaxBaseFeeRate` (10,000,000) | base rate; the batch pays `BatchFeeMultiplierPct` percent of it, the cancel `CancelFeeMultiplierPct` percent |
| `BatchFeeMultiplierPct` | 120 | batch fee multiplier |
| `CancelFeeMultiplierPct` | 175 | cancel fee multiplier |
| `MinRelayFee` | 1000 sat/kvB | no transaction of the pair pays less than this rate |
| `IncrementalRelayFee` | 1000 sat/kvB | what `cancel_b` adds on top of `fee(b)` to replace it |
| `CancelAfterBlocks` | 6 | `cancel_b` nLockTime is `SigningHeight + CancelAfterBlocks` (`Height` must not exceed `SigningHeight`) |
| `MaxFeeUtxoCount` | 1 | most fee inputs; more are added one at a time, largest first, only when needed |
| `MinBridgingInputs` | 0 | consolidation padding: spend further bridging UTXOs up to this many inputs |

A zero value of `MinRelayFee`, `IncrementalRelayFee`, the multipliers, `CancelAfterBlocks` and `MaxFeeUtxoCount` means its default. UTXOs must be `Confirmed`. Inputs are ordered by outpoint (transaction id as displayed, hex of the reversed hash, then the index): the oracle must use the same order to reproduce a batch. `BaseFeeRate` is clamped by the caller; `ReceiverOutputBudget` is approximate guidance on how many receiver outputs fit one batch; `BuildBatch` is the authority. `ErrBridgingChangeDust` is not transient: the batcher must defer or split the requests (change the set) or wait for new bridging UTXOs, never retry the same set. `MaxFee` of the cancel package must be at least `ReplacedFee` plus the incremental relay fee times the package vsize, and the relayer must alert on `ErrFeeTooHigh`.

Errors wrap `ErrFeePoolInsufficient`, `ErrInsufficientFunds`, `ErrTooManyInputs` (TRUC size or signature
limit), `ErrTooManyOutputs`, `ErrBridgingChangeDust`, `ErrFeeTooHigh` (boost above `MaxFee`), `ErrNonStandardScript`, `ErrDustOutput`, `ErrDuplicateUtxo` or `ErrInvalidParams`.

### Provider configuration notes

- `BitcoindConfig` and `EsploraConfig` treat the URL as a secret (hosted providers put the API key
  in it). They print and marshal only scheme and host; that output is for people, not for storing:
  a config read back from it is refused.
- Credentials, or a URL with a path, query or userinfo (where a key may sit), over plain `http` to a
  host that is not loopback are refused, because anyone on the path could read them. For an
  endpoint on a private network without TLS (an own node behind a VPN, say) set
  `allowInsecureHttp` to opt in. Prefer `https`, with `tls.caFile` for a private CA.
- Redirects are not followed; configure the final URL.
- `GetTx` and `GetTxStatus` of `BitcoindClient` need the node to run with `-txindex=1`.

### Checking a node or a hosted provider

`cmd/provider-check` makes every call the bridge makes against one endpoint and tells whether it can serve a role:

```sh
echo '{"url": "https://...", "network": "testnet4"}' > node.json   # a provider.BitcoindConfig; keep it out of git
go run ./cmd/provider-check -config node.json -role validator -start-height 150000 -blocks 100
go run ./cmd/provider-check -config node.json -role relayer
```

- `validator` is what every validator needs. `relayer` also needs `-txindex=1`, `scantxoutset`, `submitpackage` and the
  mempool policy of Core 29 or newer.
- `-blocks` fetches that many blocks in a row, like the indexer after downtime; use it to find the rate limit of a plan.
- Nothing is broadcast. The exit code is 1 when a call the role needs does not work.

### Fee statistics notes

- Per-block fee rate percentiles are weight-weighted as in `getblockstats`, in integer sat/kvB. `FeeRateSource.Reference` gives
  `H_fee`, the block hash window and `BaseRate = clamp(median P75, MinFeeRate, MaxFeeRate)`; it fails closed (typed errors) when the
  fee tip lags or is ahead of the node, the node's tip gives another `H_fee`, a window block is not on the node's chain, or
  statistics are missing.
- Trust: `provider.GetBlock` authenticates the transactions (Merkle root) and their witness data, hence the weight (BIP141
  witness commitment). The prevout values, and so the fees, are the word of the validator's own node, like the UTXO indexing:
  every validator must run its own node or a distinct vetted provider. A lying node can move the rate only within
  `MinFeeRate`..`MaxFeeRate`, which has no default and must be set by the operator.

### Indexer notes

```go
db, _ := indexerbbolt.NewDatabase("indexer.db")
idx, _ := indexer.NewBlockIndexer(indexer.BlockIndexerConfig{
	Network:             common.NetworkMainnet,
	StartHeight:         900_000,
	AddressesOfInterest: []string{bridgingAddress, feeAddress},
}, db, nil, logger)
syncer := indexer.NewBlockSyncer(client, idx, indexer.BlockSyncerConfig{}, nil, logger)
_ = syncer.Sync()          // fatal errors arrive on syncer.ErrorCh(), alerts on syncer.AlertCh()
txs, _ := db.GetUnprocessedConfirmedTxs(0)
```

| Field | Default | Meaning |
|---|---|---|
| `network` | required | `mainnet`, `testnet4`, `signet` or `regtest`; decides how addresses are decoded. |
| `startHeight` | 0 | First block to index on an empty database. Start at or before the first block that can pay an address of interest: earlier coins are not in the UTXO set. |
| `startHash` | unset | Optional hash of the block at `startHeight` (name a block already buried deeper than `confirmationBlockCount`, so it cannot be reorged away); a node with another block there stops the indexer (fatal). Guards against a node on the wrong chain; it is not proof-of-work verification. |
| `confirmationBlockCount` | 6 | Depth at which a block is confirmed (the tip has 1 confirmation). Accepted range 1..1000; on mainnet at least 6 unless `allowLowConfirmationsOnMainnet` is set. |
| `addressesOfInterest` | required | Bridging and fee addresses. The database remembers them together with the network, `startHeight`, `startHash` and `confirmationBlockCount`, and refuses to open under other values (`ErrStoreMismatch`). |
| `deepReorgPolicy` | `fatal` | `fatal` stops with `ErrBlockIndexerFatal` when the node replaces a confirmed block; `revert` removes the replaced blocks from the confirmed view and records their transactions (`GetRevertedTxs`). |
| `rune` | unset | A rune to follow: `id` (`block:tx` of the etching, not below `startHeight`) and `bridgingAddresses` (the addresses of interest that hold it). It must have a fixed supply: premine only, no open mint. Take the id from `ord` once the etching is too deep for a reorg. An existing database does not accept another value: reindex. |
| `pollInterval` (syncer) | 5s | Time between polls of `getbestblockhash`. `NewZMQHashBlockTrigger("tcp://host:28332", logger)` (node started with `-zmqpubhashblock`) only cuts the wait short; polling stays the source of truth. |
| `minTriggerInterval` (syncer) | 1s | Least time between the starts of two passes that a trigger starts. |
| `prevoutFailureThreshold` (syncer) | 5 | Failed passes for want of prevouts at the same position (other errors in between do not reset the count) before `ErrPersistentPrevoutsUnavailable` is sent once on `syncer.AlertCh()` (not fatal: the syncer keeps retrying; `ErrorCh()` carries fatal errors only). |

- A block is stored only with the prevout of every input (`getblock` verbosity 3). When the node cannot
  provide them (a pruned block without undo data) nothing is stored and the pass is retried.
- With `rune` set, the balances of that rune are followed over every output of the chain, at any address, from the
  etching on, so the node has to serve full blocks back to `startHeight`. `UTXO.Runes` tells the coins with runes
  from plain ones, `Tx.Runes` says what a transaction really gave to each output (credit deposits from it, never
  from the edicts), and `GetRuneSupply` returns supply, burned, bridging and circulating amounts as of a height.
  All of it is stored with the block and undone by a deep reorg. A reorg that replaces the block of the etching
  stops the indexer (`ErrEtchingReplaced`) under either `deepReorgPolicy`: look the rune up in `ord` again.
- Runes at an address of interest that is not a bridging address (the fee address) raise `ErrMisplacedRunes` on
  `syncer.AlertCh()`; the next transaction that spends that coin has to send them to a bridging address.
- Balances of other runes are not tracked. `Tx.Runes.ForeignRunes` lists the ones that an edict claims to send to
  a bridging address; runes that arrive without an edict are not seen.
- Two indexers on the same chain agree on the consensus-relevant records of every block they both cover
  (blocks, txids, outpoints, outputs, prevouts, fees, UTXO set, outbox order). `vsize` comes from
  witness data that the provider checks against the block's BIP141 witness commitment; the prevout values behind
  `fee` are the node's word.
- The store is read directly through `indexer.StorageHandler`: latest confirmed point, block by height or
  hash, height-hash lookup, UTXOs as of a confirmed height (sorted by txid in display-hex order, then
  vout), transaction by txid. bbolt takes an exclusive lock on the file, so apex-bridge reads through the
  same in-process `*bbolt.BBoltDatabase` as the indexer; a second process cannot open the file.
- Trust: each validator runs its own fully validating node. Heights, proof of work, retargeting and the prevout
  values come from it unchecked (the provider verifies that blocks hash to their header, the Merkle root, the
  witness commitment and that fees match the prevouts). Spends are found in the indexer's own UTXO set, not from the prevout scripts the node
  reports. Proof-of-work verification is a follow-up.
- Start height: an input that spends a coin of interest the indexer never saw created stops the indexer
  with `ErrStartHeightTooHigh`, on every restart. Either `startHeight` is above that coin (lower it and reindex
  into a new file) or the node lies about a prevout script (replace or check the node); a false script halts
  the indexer, no worse than a faked deep reorg. The check catches spends only, not receipts, so all
  validators must share `startHeight` and `startHash` (bridge-wide configuration).
- With `startHash` set, a reorg that replaces the block below `startHeight` or the pinned block itself is fatal and
  nothing is reverted, whatever the deep reorg policy: the pin would otherwise be bypassed. It stops at once when the
  indexer knows the anchor's hash, otherwise (nothing stored yet) when the node serves the new start block. Without it the indexer
  re-anchors (nothing confirmed yet) or follows the deep reorg policy.
- Reindexing (also after `ErrSchemaMismatch`) offers every past transaction again as unprocessed: the consumer
  must deduplicate by txid:vout before acting.
- `MarkConfirmedTxsProcessed`: retrying is safe but reports the same unknown txids again; drop them from the batch.
- A reorg below the start height before the first confirmation makes the indexer re-anchor on the new chain;
  after confirmations it is a deep reorg (fatal by default, reverted with `deepReorgPolicy: revert`).
- Operators: with the default `fatal` policy a deep reorg stops the indexer, and it stops again on every
  restart until the operator switches `deepReorgPolicy` to `revert` or wipes the database and reindexes.

## Make targets

| Target | What it does |
|---|---|
| `make lint` | `golangci-lint` with `.golangci.yml` (v2.15.0 in CI); also lints files tagged `integration`. |
| `make build` | `go build ./...` |
| `make unit-test` | All tests without build tags, with `-race -shuffle=on` and a coverage profile. |
| `make integration-test` | The tests tagged `integration` (names contain `Integration`), which need Bitcoin Core (see below). |
| `make install-bitcoind` | Installs the pinned Bitcoin Core release into `.bin/` (see below). |
| `make install-ord` | Installs the pinned `ord` release into `.bin/` (needs glibc 2.38 or newer). With `ORD_BINARY` set to the path it prints, the integration tests also compare the rune balances with `ord`. |

## Integration tests (regtest)

Integration tests carry the `//go:build integration` tag, have `Integration` in their names and
use `testutil/regtest`:

```go
node := regtest.Start(t)              // attach to the CI node, or launch a private bitcoind
node.Mine(t, 10)                      // coinbases go to the node's funder wallet
txid := node.Fund(t, address, 50_000) // pay 50,000 sats and confirm it in one block
```

`regtest.Start` attaches to the node in `BITCOIN_REGTEST_RPC_URL` (with `BITCOIN_REGTEST_RPC_USER`
and `BITCOIN_REGTEST_RPC_PASSWORD`) when it is set; otherwise it launches `bitcoind -regtest` from
`BITCOIND_BINARY` or `PATH` in a temporary directory and stops it when the test ends. Each `Node`
creates its own wallet (unloaded again when an attached test ends), so tests can share one node.
Mined coinbases and `Send`/`Fund` payments go through one `regtest-funder` wallet per node, so the
regtest subsidy halving every 150 blocks does not starve later tests. It refuses a node that is not
on regtest. The nodes run with `-acceptnonstdtxn=0` and `-txindex=1`, so what they accept is what a mainnet or
testnet4 node would relay.

Run them locally:

```bash
make install-bitcoind                                  # once; prints the bin directory
BITCOIND_BINARY=$PWD/.bin/bitcoin-32.1/bin/bitcoind make integration-test
```

`scripts/install-bitcoind.sh` downloads Bitcoin Core 32.1 from bitcoincore.org and refuses to
install it unless the tarball matches the SHA256 pinned in the script, `SHA256SUMS` lists that
hash, and `SHA256SUMS.asc` carries at least three good signatures from the builder keys in
`bitcoin-core/guix.sigs` at a pinned commit (`VERIFY_GPG=0` skips the signature check). To move
to another release, update the pinned version and hash in the script (or set `BITCOIN_VERSION`
and `BITCOIN_TARBALL_SHA256`), taking the hash only from a `SHA256SUMS` that passed the signature
check.

## CI

`.github/workflows/ci.yml` runs on pushes and pull requests to `dev` and `main`:

| Workflow | Job |
|---|---|
| `lint.yml` | `golangci-lint` v2.15.0 |
| `unit-test.yml` | `make unit-test` |
| `regtest-integration.yml` | Installs the pinned Bitcoin Core with `scripts/install-bitcoind.sh` and the pinned `ord` with `scripts/install-ord.sh`, starts `bitcoind -regtest`, runs `make integration-test` against it, and uploads `debug.log` on failure. |

Actions are pinned by commit SHA.
