package indexer

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func validGreeting() []byte {
	g := make([]byte, zmqGreetingSize)
	g[0], g[9], g[10] = 0xFF, 0x7F, 3
	copy(g[12:], "NULL")

	return g
}

func frame(flags byte, body []byte) []byte {
	return append([]byte{flags, byte(len(body))}, body...)
}

// longHeader is the header of a long-form frame claiming size bytes, without the body.
func longHeader(flags byte, size uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{flags | zmtpFlagLong}, size)
}

func readyFrame() []byte {
	return frame(zmtpFlagCommand, []byte("\x05READY\x0bSocket-Type\x00\x00\x00\x03PUB"))
}

// allocated returns the bytes allocated while f runs.
// allocated returns the fewest bytes f allocated over several runs: allocations of other goroutines
// (the runtime, other tests) only add to a sample, so the minimum is the cost of f itself.
func allocated(f func()) uint64 {
	const samples = 5

	least := ^uint64(0)

	for range samples {
		var before, after runtime.MemStats

		runtime.GC()
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)

		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}

	return least
}

const allocationSlack = 512 << 10 // far below the sizes the crafted frames claim (up to 2^64)

func TestReadFrame_RejectsWhatIsTooBigWithoutAllocatingIt(t *testing.T) {
	for name, input := range map[string][]byte{
		"long frame at the limit plus one": longHeader(0, zmqMaxFrameSize+1),
		"long frame of a gigabyte":         longHeader(0, 1<<30),
		"long frame near 2^64":             longHeader(0, ^uint64(0)),
		"long frame of 2^63":               longHeader(zmtpFlagMore, 1<<63),
		"command frame near 2^64":          longHeader(zmtpFlagCommand, ^uint64(0)-7),
	} {
		var err error

		got := allocated(func() { _, _, err = readFrame(bytes.NewReader(input)) })

		require.Error(t, err, name)
		require.Less(t, got, uint64(allocationSlack), name)
	}

	// Truncated input is an error as well, and a frame at the limit is fine.
	_, _, err := readFrame(bytes.NewReader(append(longHeader(0, 10), 1, 2, 3)))
	require.Error(t, err)

	_, _, err = readFrame(bytes.NewReader([]byte{0, 5, 1}))
	require.Error(t, err)

	_, _, err = readFrame(bytes.NewReader(nil))
	require.Error(t, err)

	body := bytes.Repeat([]byte{7}, zmqMaxFrameSize)
	flags, got, err := readFrame(bytes.NewReader(append(longHeader(0, zmqMaxFrameSize), body...)))
	require.NoError(t, err)
	require.Zero(t, flags&zmtpFlagMore)
	require.Equal(t, body, got)
}

func TestHandshake_RejectsBadPeers(t *testing.T) {
	with := func(mutate func(g []byte)) []byte {
		g := validGreeting()
		mutate(g)

		return g
	}

	for name, peer := range map[string][]byte{
		"empty":                nil,
		"short greeting":       validGreeting()[:30],
		"bad signature":        append(with(func(g []byte) { g[0] = 0x00 }), readyFrame()...),
		"signature last octet": append(with(func(g []byte) { g[9] = 0x7E }), readyFrame()...),
		"version 2":            append(with(func(g []byte) { g[10] = 2 }), readyFrame()...),
		"PLAIN mechanism":      append(with(func(g []byte) { copy(g[12:], "PLAIN") }), readyFrame()...),
		"CURVE mechanism":      append(with(func(g []byte) { copy(g[12:], "CURVE") }), readyFrame()...),
		"no READY":             validGreeting(),
		"READY is not command": append(validGreeting(), frame(0, []byte("\x05READY"))...),
		"wrong command":        append(validGreeting(), frame(zmtpFlagCommand, []byte("\x05ERROR\x00"))...),
		"short command":        append(validGreeting(), frame(zmtpFlagCommand, []byte("\x05REA"))...),
		"huge READY":           append(validGreeting(), longHeader(zmtpFlagCommand, ^uint64(0))...),
	} {
		var err error

		got := allocated(func() { err = zmtpHandshake(&bytes.Buffer{}, bytes.NewReader(peer)) })

		require.Error(t, err, name)
		require.Less(t, got, uint64(allocationSlack), name)
	}

	// A well-formed peer passes, and we sent our greeting and READY first.
	var sent bytes.Buffer

	require.NoError(t, zmtpHandshake(&sent, bytes.NewReader(append(validGreeting(), readyFrame()...))))
	require.GreaterOrEqual(t, sent.Len(), zmqGreetingSize)
	require.Equal(t, byte(0xFF), sent.Bytes()[0])
	require.Contains(t, sent.String(), "READY")
}

func newTestTrigger() *ZMQHashBlockTrigger {
	return &ZMQHashBlockTrigger{ch: make(chan struct{}, 1)}
}

func TestReadMessages_RejectsBadStreams(t *testing.T) {
	big := bytes.Repeat([]byte{1}, zmqMaxFrameSize/2+1)

	tooMany := make([]byte, 0, 4*(zmqMaxFrames+1))

	for range zmqMaxFrames + 1 {
		tooMany = append(tooMany, frame(zmtpFlagMore, []byte("x"))...)
	}

	tooBig := make([]byte, 0, 2*len(big)+20)

	for range 2 { // two frames that are each fine and together over the limit
		tooBig = append(tooBig, longHeader(zmtpFlagMore, uint64(len(big)))...)
		tooBig = append(tooBig, big...)
	}

	for name, stream := range map[string][]byte{
		"too many frames":      tooMany,
		"message over limit":   tooBig,
		"oversize frame":       longHeader(0, zmqMaxFrameSize+1),
		"frame near 2^64":      longHeader(zmtpFlagMore, ^uint64(0)),
		"truncated body":       {0, 9, 1},
		"truncated more frame": frame(zmtpFlagMore, []byte("hashblock")),
	} {
		var err error

		got := allocated(func() { err = newTestTrigger().readMessages(bytes.NewReader(stream), nil) })

		require.Error(t, err, name)
		require.Less(t, got, uint64(4*zmqMaxFrameSize), name)
	}

	// A good stream is read to its end (then EOF) and notifies once for the hashblock message,
	// ignoring commands in between and other topics.
	trigger := newTestTrigger()
	stream := frame(zmtpFlagCommand, []byte("PING"))
	stream = append(stream, frame(zmtpFlagMore, []byte("rawtx"))...)
	stream = append(stream, frame(0, []byte("body"))...)
	stream = append(stream, frame(zmtpFlagMore, []byte(zmqTopicHashBlock))...)
	stream = append(stream, frame(zmtpFlagMore, make([]byte, 32))...)
	stream = append(stream, frame(0, []byte{1, 0, 0, 0})...)

	require.Error(t, trigger.readMessages(bytes.NewReader(stream), nil)) // EOF at the end

	select {
	case <-trigger.ch:
	default:
		require.FailNow(t, "no notification for the hashblock message")
	}

	require.Empty(t, trigger.ch)
}

func TestReconnectDelay_StartsOverOnlyAfterAStableSession(t *testing.T) {
	t.Parallel()

	wait, next := reconnectDelay(zmqMinReconnect, false)
	require.Equal(t, zmqMinReconnect, wait)
	require.Equal(t, 2*zmqMinReconnect, next)

	// A peer that accepts and drops at once keeps the growing delay.
	wait, next = reconnectDelay(next, false)
	require.Equal(t, 2*zmqMinReconnect, wait)
	require.Equal(t, 4*zmqMinReconnect, next)

	// The delay is capped...
	wait, next = reconnectDelay(zmqMaxReconnect, false)
	require.Equal(t, zmqMaxReconnect, wait)
	require.Equal(t, zmqMaxReconnect, next)

	// ... and a session that lasted starts over.
	wait, next = reconnectDelay(zmqMaxReconnect, true)
	require.Equal(t, zmqMinReconnect, wait)
	require.Equal(t, 2*zmqMinReconnect, next)

	require.Greater(t, zmqStableSession, time.Second)
}

func TestReadMessages_AcceptsExactlyTheMaximumNumberOfFrames(t *testing.T) {
	t.Parallel()

	message := func(frames int) []byte {
		out := frame(zmtpFlagMore, []byte(zmqTopicHashBlock))

		for range frames - 2 {
			out = append(out, frame(zmtpFlagMore, []byte("x"))...)
		}

		return append(out, frame(0, []byte("y"))...)
	}

	trigger := newTestTrigger()
	require.Error(t, trigger.readMessages(bytes.NewReader(message(zmqMaxFrames)), nil)) // EOF after the message

	select {
	case <-trigger.ch:
	default:
		require.FailNow(t, "a message of exactly the maximum number of frames was refused")
	}

	err := newTestTrigger().readMessages(bytes.NewReader(message(zmqMaxFrames+1)), nil)
	require.ErrorContains(t, err, "too many frames")
}
