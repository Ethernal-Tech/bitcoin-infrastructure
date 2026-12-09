package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

const (
	// DefaultPollInterval is how often the syncer asks the node for its best block when
	// BlockSyncerConfig leaves it unset.
	DefaultPollInterval = 5 * time.Second

	// maxImmediateRetries bounds the repeated passes made right away when the chain moves under
	// the syncer, before it waits for the next poll.
	maxImmediateRetries = 5
)

var (
	// errChainMoved is returned by a pass during which the node's chain changed under it. The
	// pass is repeated right away.
	errChainMoved = errors.New("chain changed during the sync pass")
	// errUnknownBlock is returned when the node does not know the block the indexer is at: it is
	// behind (a lagging provider) or on another network. It is not a reorg; the syncer waits.
	errUnknownBlock = errors.New("the node does not know the indexer's latest block")
)

// BlockSyncerConfig configures a BlockSyncer.
type BlockSyncerConfig struct {
	// PollInterval is the time between two polls of getbestblockhash, also the delay before a
	// failed pass is repeated. A HeadTrigger only cuts the wait short. Default 5s.
	PollInterval time.Duration `json:"pollInterval"`
}

// BlockSyncer follows the best chain of a node and feeds it to a BlockSyncerHandler: it polls
// getbestblockhash (and also runs a pass when a HeadTrigger fires), finds where the node's chain
// leaves the one the handler has, tells the handler to roll back to that block and then rolls
// forward block by block.
//
// A pass that fails (the node is down, the prevouts of a block are missing, a response does not
// verify) changes nothing and is repeated on the next poll. Only a fatal error from the handler
// stops the syncer; it is delivered on ErrorCh.
type BlockSyncer struct {
	source  ChainSource
	handler BlockSyncerHandler
	trigger HeadTrigger
	config  BlockSyncerConfig
	logger  hclog.Logger

	// last is the newest block the handler has been given (or the point it was reset to).
	last *BlockPoint

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
	errCh  chan error
}

var (
	_ BlockRetriever = (*BlockSyncer)(nil)
	_ ErrorEmitter   = (*BlockSyncer)(nil)
	_ Closable       = (*BlockSyncer)(nil)
)

// NewBlockSyncer returns a syncer for the node source that feeds handler. trigger may be nil;
// the syncer never closes it.
func NewBlockSyncer(
	source ChainSource, handler BlockSyncerHandler, config BlockSyncerConfig, trigger HeadTrigger, logger hclog.Logger,
) *BlockSyncer {
	if config.PollInterval <= 0 {
		config.PollInterval = DefaultPollInterval
	}

	if logger == nil {
		logger = hclog.NewNullLogger()
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &BlockSyncer{
		source:  source,
		handler: handler,
		trigger: trigger,
		config:  config,
		logger:  logger,
		ctx:     ctx,
		cancel:  cancel,
		errCh:   make(chan error, 1),
	}
}

// ErrorCh delivers the fatal error that stopped the syncer.
func (s *BlockSyncer) ErrorCh() <-chan error {
	return s.errCh
}

// Sync resets the handler and starts following the chain in the background. It returns once
// the handler is reset; Close stops the syncer.
func (s *BlockSyncer) Sync() error {
	point, err := s.handler.Reset()
	if err != nil {
		return fmt.Errorf("reset handler: %w", err)
	}

	s.last = &point

	s.logger.Info("Block syncer started", "from", point.String())

	s.wg.Add(1)

	go s.run()

	return nil
}

// Close stops the syncer and waits for the pass in progress to end.
func (s *BlockSyncer) Close() error {
	s.once.Do(func() {
		s.cancel()
		s.wg.Wait()
	})

	return nil
}

// GetBlock implements BlockRetriever.
func (s *BlockSyncer) GetBlock(header BlockHeader) (*provider.Block, error) {
	return s.source.GetBlock(s.ctx, header.Hash)
}

func (s *BlockSyncer) run() {
	defer s.wg.Done()

	var notifications <-chan struct{}
	if s.trigger != nil {
		notifications = s.trigger.Notifications()
	}

	retries := 0

	for {
		err := s.syncOnce(s.ctx)

		switch {
		case err == nil:
			retries = 0
		case errors.Is(err, ErrBlockIndexerFatal):
			s.logger.Error("Block syncer stopped", "error", err)

			s.errCh <- err

			return
		case s.ctx.Err() != nil:
			return
		case errors.Is(err, errChainMoved) && retries < maxImmediateRetries:
			retries++

			continue
		default:
			s.logger.Warn("Sync pass failed, retrying", "error", err)

			retries = 0
		}

		select {
		case <-s.ctx.Done():
			return
		case <-notifications:
		case <-time.After(s.config.PollInterval):
		}
	}
}

// syncOnce brings the handler up to the node's best block. It changes the handler only through
// RollBackward and RollForward, and moves last only after the handler accepted a call.
func (s *BlockSyncer) syncOnce(ctx context.Context) error {
	if err := s.resolveStart(ctx); err != nil {
		return err
	}

	tip, err := s.source.GetBestBlockHash(ctx)
	if err != nil {
		return fmt.Errorf("get best block hash: %w", err)
	}

	if tip == s.last.Hash {
		return nil
	}

	tipHeader, err := s.source.GetBlockHeader(ctx, tip)
	if err != nil {
		return fmt.Errorf("get best block header: %w", err)
	}

	ancestor, err := s.findAncestor(ctx)
	if err != nil {
		return err
	}

	if ancestor != *s.last {
		s.logger.Warn("Chain reorganization", "from", s.last.String(), "to", ancestor.String())

		if err := s.handler.RollBackward(ancestor); err != nil {
			return fmt.Errorf("roll backward to %s: %w", ancestor, err)
		}

		s.last = &ancestor
	}

	for height := s.last.Height + 1; height <= tipHeader.Height; height++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := s.rollForward(ctx, height); err != nil {
			return err
		}
	}

	return nil
}

// resolveStart fills in the hash of the point before the configured start height.
func (s *BlockSyncer) resolveStart(ctx context.Context) error {
	if s.last.HashKnown() || s.last.Height < 0 {
		return nil
	}

	hash, err := s.source.GetBlockHash(ctx, s.last.Height)
	if err != nil {
		return fmt.Errorf("the node has no block at height %d before the start height: %w", s.last.Height, err)
	}

	s.last = &BlockPoint{Height: s.last.Height, Hash: hash}

	return nil
}

// findAncestor returns the newest block at or below last that is on the node's best chain.
func (s *BlockSyncer) findAncestor(ctx context.Context) (BlockPoint, error) {
	cur := *s.last

	for cur.Height >= 0 {
		hash, err := s.source.GetBlockHash(ctx, cur.Height)

		switch {
		case err == nil && hash == cur.Hash:
			return cur, nil
		case err != nil && !errors.Is(err, provider.ErrNotFound):
			return BlockPoint{}, fmt.Errorf("get block hash at %d: %w", cur.Height, err)
		}

		// cur is not on the best chain (or above its tip): continue with its parent.
		header, err := s.source.GetBlockHeader(ctx, cur.Hash)
		if errors.Is(err, provider.ErrNotFound) {
			return BlockPoint{}, fmt.Errorf("%w: %s", errUnknownBlock, cur)
		}

		if err != nil {
			return BlockPoint{}, fmt.Errorf("get header of %s: %w", cur, err)
		}

		if header.PrevHash == nil {
			break
		}

		cur = BlockPoint{Height: cur.Height - 1, Hash: *header.PrevHash}
	}

	return BlockPoint{Height: BeforeGenesisHeight}, nil
}

func (s *BlockSyncer) rollForward(ctx context.Context, height int64) error {
	hash, err := s.source.GetBlockHash(ctx, height)
	if errors.Is(err, provider.ErrNotFound) {
		return errChainMoved // the tip went below height
	}

	if err != nil {
		return fmt.Errorf("get block hash at %d: %w", height, err)
	}

	header, err := s.source.GetBlockHeader(ctx, hash)
	if err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			return errChainMoved
		}

		return fmt.Errorf("get header of block %s: %w", hash, err)
	}

	if header.Height != height {
		return fmt.Errorf("%w: header of %s says height %d, not %d", provider.ErrInvalidResponse,
			hash, header.Height, height)
	}

	var prev Hash
	if header.PrevHash != nil {
		prev = *header.PrevHash
	}

	if prev != s.last.Hash {
		return errChainMoved // a reorg between two calls; the next pass finds the new ancestor
	}

	next := BlockHeader{Height: height, Hash: hash, PrevHash: prev, Time: header.Time}

	if err := s.handler.RollForward(next, s); err != nil {
		return fmt.Errorf("roll forward to %s: %w", next.Point(), err)
	}

	point := next.Point()
	s.last = &point

	return nil
}
