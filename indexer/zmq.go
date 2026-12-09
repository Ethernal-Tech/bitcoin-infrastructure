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
	zmqMaxFrameSize   = 1 << 20
	zmqMaxReconnect   = 30 * time.Second
	zmqMinReconnect   = 500 * time.Millisecond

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

	ch     chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mutex sync.Mutex
	conn  net.Conn
}

var _ HeadTrigger = (*ZMQHashBlockTrigger)(nil)

// NewZMQHashBlockTrigger starts a trigger for the endpoint, such as "tcp://127.0.0.1:28332".
// Only tcp endpoints are supported.
func NewZMQHashBlockTrigger(endpoint string, logger hclog.Logger) (*ZMQHashBlockTrigger, error) {
	address, ok := strings.CutPrefix(endpoint, "tcp://")
	if !ok || address == "" {
		return nil, fmt.Errorf("%w: zmq endpoint %q is not a tcp:// endpoint", ErrInvalidConfig, endpoint)
	}

	if logger == nil {
		logger = hclog.NewNullLogger()
	}

	ctx, cancel := context.WithCancel(context.Background())
	trigger := &ZMQHashBlockTrigger{
		endpoint: address,
		logger:   logger,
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
	t.cancel()

	t.mutex.Lock()
	if t.conn != nil {
		_ = t.conn.Close()
	}
	t.mutex.Unlock()

	t.wg.Wait()

	return nil
}

func (t *ZMQHashBlockTrigger) notify() {
	select {
	case t.ch <- struct{}{}:
	default: // a pending notification is enough
	}
}

func (t *ZMQHashBlockTrigger) run() {
	defer t.wg.Done()

	delay := zmqMinReconnect

	for t.ctx.Err() == nil {
		connected, err := t.session()
		if t.ctx.Err() != nil {
			return
		}

		if connected {
			delay = zmqMinReconnect
		}

		t.logger.Warn("ZMQ hashblock subscription lost, reconnecting", "delay", delay, "error", err)

		select {
		case <-t.ctx.Done():
			return
		case <-time.After(delay):
		}

		delay = min(delay*2, zmqMaxReconnect)
	}
}

// session runs one connection until it fails. connected reports whether the handshake succeeded.
func (t *ZMQHashBlockTrigger) session() (connected bool, err error) {
	dialer := net.Dialer{Timeout: zmqDialTimeout}

	conn, err := dialer.DialContext(t.ctx, "tcp", t.endpoint)
	if err != nil {
		return false, err
	}

	t.mutex.Lock()
	t.conn = conn
	t.mutex.Unlock()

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

	return true, t.readMessages(reader)
}

func (t *ZMQHashBlockTrigger) readMessages(reader *bufio.Reader) error {
	var parts [][]byte

	for {
		flags, body, err := readFrame(reader)
		if err != nil {
			return err
		}

		if flags&zmtpFlagCommand != 0 {
			continue // PING, ERROR and the like: no heartbeat is negotiated
		}

		parts = append(parts, body)

		if flags&zmtpFlagMore != 0 {
			if len(parts) > 8 {
				return errors.New("zmq message with too many frames")
			}

			continue
		}

		if string(parts[0]) == zmqTopicHashBlock {
			t.notify()
		}

		parts = parts[:0]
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
