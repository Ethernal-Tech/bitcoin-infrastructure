// Package txbuilder constructs unsigned Bitcoin transactions: input selection, outputs,
// change and fee calculation.
//
// Build takes the outputs a transaction must have and a set of candidate inputs, picks inputs
// largest first, adds a change output unless it would be dust, and sets the fee from an
// estimate of the signed size (DustThreshold and the size estimate follow Bitcoin Core's
// defaults). It knows P2WPKH, P2TR (key path), P2PKH and P2SH-wrapped P2WPKH inputs.
//
// The bridge payouts have their own builders, which are deterministic: the same inputs give
// the same bytes on every validator. They read no clock and no randomness, iterate no map, use
// integer arithmetic with explicit rounding up for every fee, and sort with total orders (ties
// broken by outpoint).
//
//   - BuildBatch builds the payout batch b and its pre-signed cancel_b as one wallet.Batch: both
//     version 3 (TRUC), each with a pay-to-anchor output and a SKYB / SKYC tag, b with the
//     receivers aggregated per script, bridging change (never a remainder below dust: the error
//     ErrBridgingChangeDust is not transient, so the batcher changes the request set or waits
//     for new UTXOs) and one
//     fee change. The network fee is
//     ceil(exact signed vsize x base rate x 1.20) and comes only from the fee inputs, which
//     are added up to MaxFeeUtxoCount until they pay for b and cancel_b (ErrFeePoolInsufficient
//     otherwise). Coin selection is the greedy algorithm of the Cardano batcher with
//     consolidation padding and an effective value check, and the number of inputs is capped
//     by the TRUC size limit (MaxInputsPerBatch).
//   - BuildCancel builds cancel_b: it spends b's fee inputs back to the fee address, enters
//     the mempool CancelAfterBlocks after the signing height (mined one block later at the
//     earliest) and pays at least what b pays plus the
//     incremental relay fee, so that Bitcoin Core accepts it as a replacement of b.
//   - ValidateOutput is the standardness and dust rule for every receiver: P2PKH, P2SH, P2WPKH,
//     P2WSH, P2TR or a future witness version, at or above the dust limit of its class.
//   - BuildChild builds the relayer's CPFP boost of a stuck batch (or cancel) through its
//     pay-to-anchor output, within the 1,000 vB of a TRUC child, and NewPackage pairs it with
//     its parent for submitpackage.
//
// Fee rates of these builders are integers in sat/kvB.
package txbuilder
