package indexer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
)

// ZMQ hashblock trigger.
//
// Bitcoin Core publishes the hash of every new block on a ZeroMQ PUB socket
// (-zmqpubhashblock=tcp://host:port). The trigger subscribes to it with a minimal ZMTP 3.0 client
// (NULL security, SUB socket) instead of linking a ZeroMQ library: the indexer needs nothing but
// "a block may have arrived", and the dependency (a cgo binding or a large pure Go stack) would
// be much heavier than the few frames below. The message content is ignored; the syncer asks the
// node what its best block is.

const (
	zmqTopicHashBlock = "hashblock"

	zmqGreetingSize   = 64
	zmqDialTimeout    = 5 * time.Second
	zmqHandshakeLimit = 10 * time.Second
	// A hashblock message is three tiny frames; anything bigger is not from bitcoind.
	zmqMaxFrameSize = 1 << 16
	zmqMaxFrames    = 8
	zmqMaxReconnect = 30 * time.Second
	zmqMinReconnect = 500 * time.Millisecond
	// A session must have lasted this long before the reconnect delay starts over: a peer that
	// accepts and drops at once is backed off like one that is down.
	zmqStableSession = 10 * time.Second
	// A silent connection is dropped and re-opened after this long. Blocks come every ten minutes
	// on average, so it is generous; the sync passes also poll, so nothing is lost meanwhile.
	zmqIdleTimeout = 20 * time.Minute
	zmqKeepAlive   = 30 * time.Second

	zmtpFlagMore    = 0x01
	zmtpFlagLong    = 0x02
	zmtpFlagCommand = 0x04
)

// ZMQHashBlockTrigger is a HeadTrigger fed by the hashblock topic of a bitcoind ZMQ endpoint. It
// reconnects with a growing delay when the connection drops, and every (re)connect also
// triggers a pass, as blocks may have come while it was away.
type ZMQHashBlockTrigger struct {
	endpoint string
	logger   hclog.Logger

	idle time.Duration

	ch     chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

var _ HeadTrigger = (*ZMQHashBlockTrigger)(nil)

// NewZMQHashBlockTrigger starts a trigger for the endpoint, such as "tcp://127.0.0.1:28332".
// Only tcp endpoints are supported.
func NewZMQHashBlockTrigger(endpoint string, logger hclog.Logger) (*ZMQHashBlockTrigger, error) {
	return newZMQHashBlockTrigger(endpoint, logger, zmqIdleTimeout)
}

func newZMQHashBlockTrigger(endpoint string, logger hclog.Logger, idle time.Duration) (*ZMQHashBlockTrigger, error) {
	// The error does not repeat the endpoint: it is configuration and may hold something private.
	address, ok := strings.CutPrefix(endpoint, "tcp://")
	if !ok {
		return nil, fmt.Errorf("%w: the zmq endpoint must be tcp://host:port", ErrInvalidConfig)
	}

	host, port, err := net.SplitHostPort(address)
	if portNumber, convErr := strconv.ParseUint(port, 10, 16); err != nil || host == "" || convErr != nil ||
		portNumber == 0 {
		return nil, fmt.Errorf("%w: the zmq endpoint must be tcp://host:port", ErrInvalidConfig)
	}

	if logger == nil {
		logger = hclog.NewNullLogger()
	}

	ctx, cancel := context.WithCancel(context.Background())
	trigger := &ZMQHashBlockTrigger{
		endpoint: address,
		logger:   logger,
		idle:     idle,
		ch:       make(chan struct{}, 1),
		ctx:      ctx,
		cancel:   cancel,
	}

	trigger.wg.Add(1)

	go trigger.run()

	return trigger, nil
}

// Notifications implements HeadTrigger.
func (t *ZMQHashBlockTrigger) Notifications() <-chan struct{} {
	return t.ch
}

// Close implements HeadTrigger.
func (t *ZMQHashBlockTrigger) Close() error {
	t.cancel() // closes the connection of the session in progress, see session

	t.wg.Wait()

	return nil
}

func (t *ZMQHashBlockTrigger) notify() {
	select {
	case t.ch <- struct{}{}:
	default: // a pending notification is enough
	}
}

// reconnectDelay returns how long to wait before the next connection attempt and the delay after
// it. The delay doubles up to zmqMaxReconnect and starts over only after a stable session.
func reconnectDelay(current time.Duration, stableSession bool) (wait, next time.Duration) {
	if stableSession {
		current = zmqMinReconnect
	}

	return current, min(current*2, zmqMaxReconnect)
}

// logCause returns the error without the endpoint a *net.OpError carries (dial tcp host:port: ...)
// or the host a *net.DNSError names; both are configuration and may hold something private.
func logCause(err error) error {
	// A resolution error names the host, so it is replaced by fixed text.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return errors.New("name resolution failed")
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err
	}

	return err
}

func (t *ZMQHashBlockTrigger) run() {
	defer t.wg.Done()

	delay := zmqMinReconnect
	timer := time.NewTimer(time.Hour)

	defer timer.Stop()

	for t.ctx.Err() == nil {
		started := time.Now().UTC()
		connected, err := t.session()

		if t.ctx.Err() != nil {
			return
		}

		var wait time.Duration

		wait, delay = reconnectDelay(delay, connected && time.Since(started) >= zmqStableSession)

		t.logger.Warn("ZMQ hashblock subscription lost, reconnecting", "delay", wait, "error", logCause(err))

		resetTimer(timer, wait)

		select {
		case <-t.ctx.Done():
			return
		case <-timer.C:
		}
	}
}

// session runs one connection until it fails. connected reports whether the handshake succeeded.
func (t *ZMQHashBlockTrigger) session() (connected bool, err error) {
	dialer := net.Dialer{Timeout: zmqDialTimeout, KeepAlive: zmqKeepAlive}

	conn, err := dialer.DialContext(t.ctx, "tcp", t.endpoint)
	if err != nil {
		return false, err
	}

	// Close ends the session whenever it is, also when it comes right after the dial returned: the
	// function runs at once if the context is already done.
	stop := context.AfterFunc(t.ctx, func() { _ = conn.Close() })
	defer stop()

	defer conn.Close()

	reader := bufio.NewReader(conn)

	_ = conn.SetDeadline(time.Now().UTC().Add(zmqHandshakeLimit))

	if err := zmtpHandshake(conn, reader); err != nil {
		return false, err
	}

	if err := writeFrame(conn, 0, append([]byte{1}, zmqTopicHashBlock...)); err != nil { // subscribe
		return false, err
	}

	_ = conn.SetDeadline(time.Time{})

	t.notify() // blocks may have come while no connection was open

	return true, t.readMessages(reader, func() { _ = conn.SetReadDeadline(time.Now().UTC().Add(t.idle)) })
}

// readMessages reads messages until the connection fails. beforeRead, when not nil, runs before
// every frame is read (it arms the idle deadline).
func (t *ZMQHashBlockTrigger) readMessages(reader io.Reader, beforeRead func()) error {
	var (
		parts [][]byte
		size  int
	)

	for {
		if beforeRead != nil {
			beforeRead()
		}

		flags, body, err := readFrame(reader)
		if err != nil {
			return err
		}

		if flags&zmtpFlagCommand != 0 {
			continue // PING, ERROR and the like: no heartbeat is negotiated
		}

		parts = append(parts, body)

		if size += len(body); size > zmqMaxFrameSize {
			return errors.New("zmq message too large")
		}

		if flags&zmtpFlagMore != 0 {
			if len(parts) >= zmqMaxFrames {
				return errors.New("zmq message with too many frames")
			}

			continue
		}

		if string(parts[0]) == zmqTopicHashBlock {
			t.notify()
		}

		parts, size = parts[:0], 0
	}
}

// zmtpHandshake exchanges the ZMTP 3.0 greeting and the READY commands of a NULL-security SUB
// socket.
func zmtpHandshake(conn io.Writer, reader io.Reader) error {
	greeting := make([]byte, zmqGreetingSize)
	greeting[0] = 0xFF
	greeting[9] = 0x7F
	greeting[10] = 3 // version 3.0
	copy(greeting[12:], "NULL")

	if _, err := conn.Write(greeting); err != nil {
		return fmt.Errorf("zmq greeting: %w", err)
	}

	peer := make([]byte, zmqGreetingSize)
	if _, err := io.ReadFull(reader, peer); err != nil {
		return fmt.Errorf("zmq greeting: %w", err)
	}

	if peer[0] != 0xFF || peer[9]&0x01 != 0x01 || peer[10] < 3 {
		return errors.New("zmq peer does not speak ZMTP 3.x")
	}

	if !bytes.HasPrefix(peer[12:32], []byte("NULL")) {
		return errors.New("zmq peer wants a security mechanism other than NULL")
	}

	var ready bytes.Buffer

	ready.WriteByte(byte(len("READY")))
	ready.WriteString("READY")
	ready.WriteByte(byte(len("Socket-Type")))
	ready.WriteString("Socket-Type")
	ready.Write(binary.BigEndian.AppendUint32(nil, uint32(len("SUB"))))
	ready.WriteString("SUB")

	if err := writeFrame(conn, zmtpFlagCommand, ready.Bytes()); err != nil {
		return fmt.Errorf("zmq ready: %w", err)
	}

	flags, body, err := readFrame(reader)
	if err != nil {
		return fmt.Errorf("zmq ready: %w", err)
	}

	if flags&zmtpFlagCommand == 0 || len(body) < 6 || string(body[1:6]) != "READY" {
		return errors.New("zmq peer did not answer READY")
	}

	return nil
}

func writeFrame(w io.Writer, flags byte, body []byte) error {
	var frame bytes.Buffer

	if len(body) > 255 {
		frame.WriteByte(flags | zmtpFlagLong)
		frame.Write(binary.BigEndian.AppendUint64(nil, uint64(len(body))))
	} else {
		frame.WriteByte(flags)
		frame.WriteByte(byte(len(body))) //nolint:gosec // at most 255 bytes here
	}

	frame.Write(body)

	_, err := w.Write(frame.Bytes())

	return err
}

func readFrame(r io.Reader) (flags byte, body []byte, err error) {
	var header [1]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}

	flags = header[0]

	var size uint64

	if flags&zmtpFlagLong != 0 {
		var raw [8]byte
		if _, err := io.ReadFull(r, raw[:]); err != nil {
			return 0, nil, err
		}

		size = binary.BigEndian.Uint64(raw[:])
	} else {
		var raw [1]byte
		if _, err := io.ReadFull(r, raw[:]); err != nil {
			return 0, nil, err
		}

		size = uint64(raw[0])
	}

	if size > zmqMaxFrameSize {
		return 0, nil, fmt.Errorf("zmq frame of %d bytes", size)
	}

	body = make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}

	return flags, body, nil
}
