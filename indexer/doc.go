// Package indexer follows a Bitcoin chain over bitcoind JSON-RPC and keeps the state the bridge
// needs: confirmed blocks with a reorg-safe confirmation queue, the UTXO set of the addresses of
// interest, per-block feerate statistics, and an outbox of confirmed transactions.
package indexer
