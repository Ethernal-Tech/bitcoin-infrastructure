package indexer_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
)

// fakePublisher is a ZMTP 3.0 PUB socket (NULL security) that publishes on demand.
type fakePublisher struct {
	listener net.Listener
	conns    chan net.Conn
}

func newFakePublisher(t *testing.T) *fakePublisher {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	p := &fakePublisher{listener: listener, conns: make(chan net.Conn, 4)}

	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			if p.handshake(conn) == nil {
				p.conns <- conn
			} else {
				_ = conn.Close()
			}
		}
	}()

	return p
}

func (p *fakePublisher) endpoint() string { return "tcp://" + p.listener.Addr().String() }

func zmtpFrame(flags byte, body []byte) []byte {
	if len(body) > 255 {
		return append(append([]byte{flags | 0x02}, binary.BigEndian.AppendUint64(nil, uint64(len(body)))...), body...)
	}

	return append([]byte{flags, byte(len(body))}, body...)
}

func readZMTPFrame(r io.Reader) (flags byte, body []byte, err error) {
	var head [2]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}

	body = make([]byte, head[1])
	_, err = io.ReadFull(r, body)

	return head[0], body, err
}

func (p *fakePublisher) handshake(conn net.Conn) error {
	greeting := make([]byte, 64)
	greeting[0], greeting[9], greeting[10] = 0xFF, 0x7F, 3
	copy(greeting[12:], "NULL")
	greeting[32] = 1 // as server

	if _, err := conn.Write(greeting); err != nil {
		return err
	}

	if _, err := io.ReadFull(conn, make([]byte, 64)); err != nil {
		return err
	}

	var ready bytes.Buffer

	ready.WriteString("\x05READY\x0bSocket-Type\x00\x00\x00\x03PUB")

	if _, err := conn.Write(zmtpFrame(0x04, ready.Bytes())); err != nil {
		return err
	}

	flags, body, err := readZMTPFrame(conn) // the client's READY
	if err != nil || flags != 0x04 || !bytes.Contains(body, []byte("SUB")) {
		return io.ErrUnexpectedEOF
	}

	flags, body, err = readZMTPFrame(conn) // the subscription
	if err != nil || flags != 0 || !bytes.Equal(body, append([]byte{1}, "hashblock"...)) {
		return io.ErrUnexpectedEOF
	}

	return nil
}

// publish sends a hashblock message (topic, hash, sequence) on conn, as bitcoind does.
func publish(t *testing.T, conn net.Conn, topic string) {
	t.Helper()

	msg := append(zmtpFrame(0x01, []byte(topic)), zmtpFrame(0x01, make([]byte, 32))...)
	msg = append(msg, zmtpFrame(0x00, []byte{1, 0, 0, 0})...)

	_, err := conn.Write(msg)
	require.NoError(t, err)
}

func expectNotification(t *testing.T, trigger indexer.HeadTrigger) {
	t.Helper()

	select {
	case <-trigger.Notifications():
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no notification")
	}
}

func expectNoNotification(t *testing.T, trigger indexer.HeadTrigger) {
	t.Helper()

	select {
	case <-trigger.Notifications():
		require.FailNow(t, "unexpected notification")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestZMQHashBlockTrigger(t *testing.T) {
	t.Parallel()

	pub := newFakePublisher(t)

	trigger, err := indexer.NewZMQHashBlockTrigger(pub.endpoint(), nil)
	require.NoError(t, err)

	t.Cleanup(func() { _ = trigger.Close() })

	conn := <-pub.conns

	expectNotification(t, trigger) // connecting triggers a pass: blocks may have come meanwhile
	expectNoNotification(t, trigger)

	publish(t, conn, "hashblock")
	expectNotification(t, trigger)

	// Other topics are not a new block; several blocks in a row collapse into one pending hint.
	publish(t, conn, "rawtx")
	expectNoNotification(t, trigger)

	publish(t, conn, "hashblock")
	publish(t, conn, "hashblock")
	expectNotification(t, trigger)

	// The connection drops: the trigger reconnects, and says so.
	require.NoError(t, conn.Close())

	conn = <-pub.conns

	expectNotification(t, trigger)
	publish(t, conn, "hashblock")
	expectNotification(t, trigger)

	require.NoError(t, trigger.Close())
	require.NoError(t, trigger.Close())
}

func TestZMQHashBlockTrigger_RejectsOtherEndpointsWithoutEchoingThem(t *testing.T) {
	t.Parallel()

	for _, endpoint := range []string{
		"", "ipc:///tmp/secret-path", "secret-host:28332", "tcp://", "tcp://user:pw-secret@host", "tcp://:28332",
		"tcp://secret-host:",
	} {
		_, err := indexer.NewZMQHashBlockTrigger(endpoint, nil)
		require.ErrorIs(t, err, indexer.ErrInvalidConfig, endpoint)
		require.NotContains(t, err.Error(), "secret", "the error must not repeat the configured endpoint")
	}
}

func TestZMQHashBlockTrigger_ReconnectsWhenTheConnectionGoesSilent(t *testing.T) {
	t.Parallel()

	pub := newFakePublisher(t)

	trigger, err := indexer.NewZMQHashBlockTriggerWithIdle(pub.endpoint(), nil, 200*time.Millisecond)
	require.NoError(t, err)

	t.Cleanup(func() { _ = trigger.Close() })

	first := <-pub.conns

	defer first.Close()

	expectNotification(t, trigger)

	// The peer says nothing: after the idle timeout the trigger drops the connection and dials again.
	select {
	case second := <-pub.conns:
		defer second.Close()
	case <-time.After(10 * time.Second):
		require.FailNow(t, "a silent connection was never replaced")
	}

	expectNotification(t, trigger) // a new connection triggers a pass
}

func TestZMQHashBlockTrigger_CloseDoesNotWaitForAStalledPeer(t *testing.T) {
	t.Parallel()

	// A server that accepts and never answers the handshake.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	t.Cleanup(func() { _ = listener.Close() })

	accepted := make(chan net.Conn, 4)

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			accepted <- conn
		}
	}()

	trigger, err := indexer.NewZMQHashBlockTrigger("tcp://"+listener.Addr().String(), nil)
	require.NoError(t, err)

	conn := <-accepted

	defer conn.Close()

	done := make(chan struct{})

	go func() {
		_ = trigger.Close()

		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second): // the handshake limit is 10s
		require.FailNow(t, "Close waited for the stalled handshake")
	}
}

func TestZMQHashBlockTrigger_CloseRightAfterCreationIsClean(t *testing.T) {
	t.Parallel()

	pub := newFakePublisher(t)

	for range 20 { // Close races the dial and the handshake
		trigger, err := indexer.NewZMQHashBlockTrigger(pub.endpoint(), nil)
		require.NoError(t, err)

		done := make(chan struct{})

		go func() {
			_ = trigger.Close()

			close(done)
		}()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			require.FailNow(t, "Close hung")
		}
	}
}

func TestZMQHashBlockTrigger_UnreachableEndpointIsNotFatal(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	endpoint := "tcp://" + listener.Addr().String()
	require.NoError(t, listener.Close())

	trigger, err := indexer.NewZMQHashBlockTrigger(endpoint, nil)
	require.NoError(t, err)

	expectNoNotification(t, trigger)
	require.NoError(t, trigger.Close())
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func TestZMQHashBlockTrigger_DialErrorsAreLoggedWithoutTheEndpoint(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	address := listener.Addr().String()
	require.NoError(t, listener.Close()) // nothing listens there any more

	out := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: out, Level: hclog.Warn})

	trigger, err := indexer.NewZMQHashBlockTrigger("tcp://"+address, logger)
	require.NoError(t, err)

	t.Cleanup(func() { _ = trigger.Close() })

	require.Eventually(t, func() bool { return strings.Contains(out.String(), "reconnecting") },
		10*time.Second, 5*time.Millisecond)

	// The wording of the cause is the OS's; only the absence of the endpoint is asserted.
	require.NotContains(t, out.String(), address, "the log must not repeat the configured endpoint")
}

func TestZMQHashBlockTrigger_ResolutionErrorsDoNotNameTheHost(t *testing.T) {
	t.Parallel()

	out := &syncBuffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: out, Level: hclog.Warn})

	trigger, err := indexer.NewZMQHashBlockTrigger("tcp://secret-host.invalid:28332", logger)
	require.NoError(t, err)

	t.Cleanup(func() { _ = trigger.Close() })

	require.Eventually(t, func() bool { return strings.Contains(out.String(), "reconnecting") },
		30*time.Second, 5*time.Millisecond)

	require.NotContains(t, out.String(), "secret-host", "the host name must not reach the log")
	require.Contains(t, out.String(), "name resolution failed")
}
