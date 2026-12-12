package index

import (
	"context"

	"github.com/octobocto/drivechain-esplora/internal/chain"
	"github.com/octobocto/drivechain-esplora/internal/store"
)

// BlockSource reads one block and what its body does not carry.
type BlockSource interface {
	ReadBlock(ctx context.Context, node *chain.Node, st *store.Store, height uint32, hash chain.Hash) (
		*chain.Block, chain.BlockIndex, error)
}

// MempoolSource reads the transactions that no block carries yet.
type MempoolSource interface {
	ReadMempool(ctx context.Context, node *chain.Node) ([]chain.MempoolTx, error)
}

// NodeIndexSource reads a node that serves get_block_index and list_mempool.
type NodeIndexSource struct{}

// ReadBlock returns nil when the node holds no header for the hash.
func (NodeIndexSource) ReadBlock(
	ctx context.Context, node *chain.Node, _ *store.Store, _ uint32, hash chain.Hash,
) (*chain.Block, chain.BlockIndex, error) {
	block, err := node.GetBlock(ctx, hash)
	if err != nil || block == nil {
		return nil, chain.BlockIndex{}, err
	}
	blockIndex, err := node.GetBlockIndex(ctx, hash)
	if err != nil {
		return nil, chain.BlockIndex{}, err
	}
	return block, blockIndex, nil
}

func (NodeIndexSource) ReadMempool(ctx context.Context, node *chain.Node) ([]chain.MempoolTx, error) {
	return node.ListMempool(ctx)
}
