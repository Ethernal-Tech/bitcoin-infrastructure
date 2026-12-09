// Package txbuilder constructs unsigned Bitcoin transactions: input selection, outputs,
// change and fee calculation.
//
// Build takes the outputs a transaction must have and a set of candidate inputs, picks inputs
// largest first, adds a change output unless it would be dust, and sets the fee from an
// estimate of the signed size (DustThreshold and the size estimate follow Bitcoin Core's
// defaults). It knows P2WPKH, P2TR (key path), P2PKH and P2SH-wrapped P2WPKH inputs.
package txbuilder
