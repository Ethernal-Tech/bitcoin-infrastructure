// Package sendtx defines the SKY note a Bitcoin deposit carries and builds the deposit transaction.
//
// The note is the payload of one OP_RETURN output: destination chain, receiver and fees (see the
// layout at Version1). Note, DecodeNote, ParseNoteScript and ParseDeposit are the single parser the
// oracle and the website's indexer import. ParseDeposit validates a whole transaction: exactly
// one output to the bridge address, exactly one SKY output, and fees that do not exceed the
// amount paid to the bridge. CreateBridgingTx builds the unsigned deposit as a PSBT for the
// user's wallet to sign; CreateSendTx is the generic transfer used to fund accounts in tests.
package sendtx
