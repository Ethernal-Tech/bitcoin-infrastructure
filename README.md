# bitcoin-infrastructure

Go library for Bitcoin support in Skyline. It does for Bitcoin what `cardano-infrastructure` and
`solana-infrastructure` do for their chains: it follows the chain, holds keys and builds, signs and
sends transactions for the bridge components (`apex-bridge`) and the bridge web services (`apex-web`).

Module: `github.com/Ethernal-Tech/bitcoin-infrastructure`, Go 1.27.3.

## Package layout

| Package | Content |
|---|---|
| `common/` | Shared helpers: network parameters for mainnet, testnet4, signet and regtest (`ParseNetwork`, `Network.Params`); `ExecuteWithRetry` from `cardano-infrastructure`; rate limiting for third-party HTTP APIs (`NewRateLimitedHTTPClient`, per-method limits with 429 cool-down in `MutexRPCClient` / `WithRPCLimits`). |
| `indexer/` | Follows the chain over bitcoind JSON-RPC: confirmation queue with reorg handling, UTXO set of the addresses of interest, per-block feerate statistics, outbox of confirmed transactions. |
| `indexer/db/bbolt` | bbolt storage for the indexer. |
| `wallet/` | BIP340 keys and the two-key `Wallet` (payment and fee) kept in a `secrets` manager, k-of-n `multi_a` Taproot scripts with the NUMS internal key, bech32m addresses for every network, BIP341 script-path sighash and signing, proof of possession. Witness batches and assembly come later. |
| `sendtx/` | The SKY v1 deposit note (`OP_RETURN` with destination chain, receiver and fees) and its strict codec, `ParseDeposit` (the oracle's deposit validation: one bridge output, one SKY output, bridged amount, refund script), `CreateBridgingTx` / `CreateFundTx` (unsigned PSBT for the user's wallet) and `CreateSendTx` (generic transfer for e2e funding). |
| `provider/` | `ITxProvider` (UTXOs, tip, fee estimate in sat/vB, broadcast, transaction, transaction status) with two backends: `BitcoindClient` (JSON-RPC to an own node or hosted provider: the indexer and relayer calls incl. `getblock` verbosity 3, `testmempoolaccept` and `submitpackage`; UTXOs through `scantxoutset`) and `EsploraClient` (Esplora/mempool REST for the website). Retries through `common.ExecuteWithRetry`; typed errors (`ErrAlreadyKnown`, `ErrAlreadyInChain`, `ErrMissingInputs`, ...). |
| `txbuilder/` | Unsigned transaction construction: input selection (largest first), outputs, change with explicit dust handling, fee from the estimated signed size and a sat/vB rate. |
| `runes/` | Runes protocol data in OP_RETURN outputs. |
| `cmd/` | Command-line tools. |
| `testutil/regtest` | Integration test helper: start, attach to and stop a regtest bitcoind, mine blocks, fund addresses. |
| `gorules/` | ruleguard rules run by the linter (no `0777` file modes, no `panic`, `time.Now()` must be UTC). |

`indexer`, `runes` and `cmd` hold only their package documentation so far; their code is added by
later tasks.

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

## Make targets

| Target | What it does |
|---|---|
| `make lint` | `golangci-lint` with `.golangci.yml` (v2.15.0 in CI); also lints files tagged `integration`. |
| `make build` | `go build ./...` |
| `make unit-test` | All tests without build tags, with `-race -shuffle=on` and a coverage profile. |
| `make integration-test` | The tests tagged `integration` (names contain `Integration`), which need Bitcoin Core (see below). |
| `make install-bitcoind` | Installs the pinned Bitcoin Core release into `.bin/` (see below). |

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
| `regtest-integration.yml` | Installs the pinned Bitcoin Core with `scripts/install-bitcoind.sh`, starts `bitcoind -regtest`, runs `make integration-test` against it, and uploads `debug.log` on failure. |

Actions are pinned by commit SHA.
