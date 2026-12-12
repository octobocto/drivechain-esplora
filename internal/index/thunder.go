package index

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	"github.com/octobocto/drivechain-esplora/internal/chain"
	"github.com/octobocto/drivechain-esplora/internal/chain/thunder"
	"github.com/octobocto/drivechain-esplora/internal/mainchain"
	"github.com/octobocto/drivechain-esplora/internal/store"
)

// bundleFailureGap is thunder's WITHDRAWAL_BUNDLE_FAILURE_GAP: the node drops
// a bundle that the mainchain did not take this many blocks after it was built.
const bundleFailureGap = 4

// PegSource reads the mainchain events of one sidechain slot.
type PegSource interface {
	TwoWayPegData(ctx context.Context, slot uint32, start *string, end string) ([]mainchain.PegBlock, error)
}

// thunderStore is what ThunderSource reads from the index.
type thunderStore interface {
	BlockAtHeight(ctx context.Context, height uint32) (store.BlockRow, error)
	UnspentWithdrawals(ctx context.Context) ([]store.WithdrawalOutput, error)
	BundlesBuiltAt(ctx context.Context, height uint32) ([]chain.Hash, error)
	BundleReturned(ctx context.Context, m6id chain.Hash) (bool, error)
}

// ThunderSource reads a thunder node that serves no get_block_index. The
// enforcer gives the deposits and the bundle events, and the node's own
// bundle records give the outputs each bundle spent.
type ThunderSource struct {
	Peg     PegSource
	Slot    uint32
	Decoder chain.Decoder
}

func (s ThunderSource) ReadBlock(
	ctx context.Context, node *chain.Node, st *store.Store, height uint32, hash chain.Hash,
) (*chain.Block, chain.BlockIndex, error) {
	return s.read(ctx, node, st, height, hash)
}

func (s ThunderSource) read(
	ctx context.Context, node thunder.Caller, st thunderStore, height uint32, hash chain.Hash,
) (*chain.Block, chain.BlockIndex, error) {
	verbose, err := thunder.GetVerboseBlock(ctx, node, hash)
	if err != nil || verbose == nil {
		return nil, chain.BlockIndex{}, err
	}
	block := &verbose.Block
	if len(verbose.Canonical) != len(block.Body.Transactions) {
		return nil, chain.BlockIndex{}, fmt.Errorf(
			"block %s has %d transactions but %d encodings",
			hash, len(block.Body.Transactions), len(verbose.Canonical))
	}

	var out chain.BlockIndex
	for _, raw := range verbose.Canonical {
		out.Txs = append(out.Txs, chain.TxInfo{
			Txid: thunder.Txid(raw), Size: uint64(len(raw)), Raw: raw,
		})
	}

	parentMain, err := parentMainHash(ctx, st, height, block)
	if err != nil {
		return nil, chain.BlockIndex{}, err
	}
	pegBlocks, err := s.pegEvents(ctx, parentMain, block.Header.PrevMainHash)
	if err != nil {
		return nil, chain.BlockIndex{}, err
	}

	bundles := bundleReader{node: node, known: map[chain.Hash]*thunder.BundleInfo{}}
	returned := map[chain.Hash]bool{}
	for _, peg := range pegBlocks {
		for _, event := range peg.Events {
			switch {
			case event.Deposit != nil:
				deposit, err := depositOutput(*event.Deposit)
				if err != nil {
					return nil, chain.BlockIndex{}, fmt.Errorf("mainchain block %s: %w", peg.Hash, err)
				}
				out.Deposits = append(out.Deposits, deposit)
			case event.Bundle != nil:
				returns, err := s.bundleEvent(ctx, st, &bundles, returned, *event.Bundle, height)
				if err != nil {
					return nil, chain.BlockIndex{}, fmt.Errorf("mainchain block %s: %w", peg.Hash, err)
				}
				out.BundleReturns = append(out.BundleReturns, returns...)
			}
		}
	}

	drops, err := s.droppedBundleReturns(ctx, st, &bundles, height, block.Header.PrevMainHash)
	if err != nil {
		return nil, chain.BlockIndex{}, err
	}
	out.BundleReturns = append(out.BundleReturns, drops...)

	if out.BundleSpends, err = s.bundleSpends(ctx, node, st, &bundles, height, block, out); err != nil {
		return nil, chain.BlockIndex{}, err
	}
	return block, out, nil
}

// parentMainHash is the mainchain block the parent header names. Genesis has
// no parent and answers nil.
func parentMainHash(
	ctx context.Context, st thunderStore, height uint32, block *chain.Block,
) (*chain.BitcoinHash, error) {
	if block.Header.PrevSideHash == nil {
		if height != 0 {
			return nil, fmt.Errorf("block at height %d names no parent", height)
		}
		return nil, nil
	}
	if height == 0 {
		return nil, fmt.Errorf("genesis names parent %s", block.Header.PrevSideHash)
	}
	parent, err := st.BlockAtHeight(ctx, height-1)
	if err != nil {
		return nil, fmt.Errorf("read the parent of height %d: %w", height, err)
	}
	if parent.Hash != *block.Header.PrevSideHash {
		return nil, fmt.Errorf("block at height %d names parent %s, but the index holds %s",
			height, block.Header.PrevSideHash, parent.Hash)
	}
	return &parent.MainHash, nil
}

// pegEvents reads the events after the mainchain block start, up to and
// including end. A nil start reads every block up to end, as the node does
// for genesis.
func (s ThunderSource) pegEvents(
	ctx context.Context, start *chain.BitcoinHash, end chain.BitcoinHash,
) ([]mainchain.PegBlock, error) {
	var startHex *string
	if start != nil {
		text := start.String()
		startHex = &text
	}
	blocks, err := s.Peg.TwoWayPegData(ctx, s.Slot, startHex, end.String())
	if err != nil {
		return nil, fmt.Errorf("read peg events up to %s: %w", end, err)
	}
	return blocks, nil
}

// depositOutput is the output the node creates for one deposit.
func depositOutput(deposit mainchain.Deposit) (chain.Deposit, error) {
	var txid chain.BitcoinHash
	if err := json.Unmarshal([]byte(strconv.Quote(deposit.Txid)), &txid); err != nil {
		return chain.Deposit{}, fmt.Errorf("deposit txid: %w", err)
	}
	return chain.Deposit{
		OutPoint: chain.OutPoint{Kind: chain.KindDeposit, Source: chain.Hash(txid), Vout: deposit.Vout},
		Output: chain.Output{
			Address: thunder.DepositAddress(deposit.Address),
			Content: json.RawMessage(fmt.Sprintf(`{"Value":%d}`, deposit.ValueSats)),
		},
	}, nil
}

// bundleEvent returns the outputs a failed bundle creates again. The node does
// that once, and only for a bundle it built itself.
func (s ThunderSource) bundleEvent(
	ctx context.Context, st thunderStore, bundles *bundleReader,
	returned map[chain.Hash]bool, event mainchain.BundleEvent, height uint32,
) ([]chain.BundleReturn, error) {
	m6id := chain.Hash(event.M6id)
	switch event.Status {
	case mainchain.BundleSubmitted:
		return nil, nil
	case mainchain.BundleSucceeded:
		info, err := bundles.get(ctx, m6id)
		if err != nil {
			return nil, err
		}
		if info.UnknownConfirmed {
			return nil, fmt.Errorf("bundle %s is an unknown bundle that the mainchain paid out, "+
				"which spends every output, and this index cannot follow that",
				chain.BitcoinHash(m6id))
		}
		return nil, nil
	case mainchain.BundleFailed:
		if returned[m6id] {
			return nil, nil
		}
		done, err := st.BundleReturned(ctx, m6id)
		if err != nil || done {
			return nil, err
		}
		info, err := bundles.get(ctx, m6id)
		if err != nil || info.Known == nil {
			return nil, err
		}
		returned[m6id] = true
		return bundleReturns(m6id, height, info.Known), nil
	default:
		return nil, fmt.Errorf("bundle %s has unknown status %q", chain.BitcoinHash(m6id), event.Status)
	}
}

// droppedBundleReturns returns the outputs of a bundle that the node built
// bundleFailureGap blocks ago and that the mainchain never took.
func (s ThunderSource) droppedBundleReturns(
	ctx context.Context, st thunderStore, bundles *bundleReader,
	height uint32, mainHash chain.BitcoinHash,
) ([]chain.BundleReturn, error) {
	if height < bundleFailureGap {
		return nil, nil
	}
	builtAt := height - bundleFailureGap
	built, err := st.BundlesBuiltAt(ctx, builtAt)
	if err != nil {
		return nil, err
	}
	switch len(built) {
	case 0:
		return nil, nil
	case 1:
	default:
		return nil, fmt.Errorf("the index holds %d bundles built at height %d, want at most 1",
			len(built), builtAt)
	}
	m6id := built[0]

	row, err := st.BlockAtHeight(ctx, builtAt)
	if err != nil {
		return nil, fmt.Errorf("read the block that built bundle %s: %w", chain.BitcoinHash(m6id), err)
	}
	pegBlocks, err := s.pegEvents(ctx, &row.MainHash, mainHash)
	if err != nil {
		return nil, err
	}
	for _, peg := range pegBlocks {
		for _, event := range peg.Events {
			if event.Bundle != nil && event.Bundle.Status == mainchain.BundleSubmitted &&
				chain.Hash(event.Bundle.M6id) == m6id {
				return nil, nil
			}
		}
	}

	info, err := bundles.get(ctx, m6id)
	if err != nil {
		return nil, err
	}
	if info.Known == nil {
		return nil, fmt.Errorf("the node does not know pending bundle %s", chain.BitcoinHash(m6id))
	}
	return bundleReturns(m6id, height, info.Known), nil
}

// bundleReturns creates each output a bundle spent again, at height, in the
// bundle's own order.
func bundleReturns(m6id chain.Hash, height uint32, bundle *thunder.Bundle) []chain.BundleReturn {
	out := make([]chain.BundleReturn, 0, len(bundle.SpendUtxos))
	for vout, spent := range bundle.SpendUtxos {
		out = append(out, chain.BundleReturn{
			OutPoint: chain.OutPoint{
				Kind:   chain.KindUnsuccessfulWithdrawal,
				Source: m6id,
				Height: height,
				Vout:   uint32(vout),
			},
			Output: spent.Output,
		})
	}
	return out
}

// bundleSpends returns the outputs of the bundle the node built after this
// block's transactions, if it built one. The node records which bundle spent
// each output, and a bundle commits to the height that built it.
func (s ThunderSource) bundleSpends(
	ctx context.Context, node thunder.Caller, st thunderStore, bundles *bundleReader,
	height uint32, block *chain.Block, blockIndex chain.BlockIndex,
) ([]chain.BundleSpend, error) {
	candidates, err := s.withdrawalCandidates(ctx, st, block, blockIndex)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}

	seen := map[chain.Address]bool{}
	var addresses []chain.Address
	for _, address := range candidates {
		if !seen[address] {
			seen[address] = true
			addresses = append(addresses, address)
		}
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].String() < addresses[j].String() })
	stxos, err := thunder.Stxos(ctx, node, addresses)
	if err != nil {
		return nil, err
	}

	var m6ids []chain.Hash
	checked := map[chain.Hash]bool{}
	for _, stxo := range stxos {
		if stxo.InPoint.Kind != chain.SpendWithdrawal || checked[stxo.InPoint.Source] {
			continue
		}
		if _, ok := candidates[string(stxo.OutPoint.Key())]; !ok {
			continue
		}
		checked[stxo.InPoint.Source] = true
		m6ids = append(m6ids, stxo.InPoint.Source)
	}

	var builtID chain.Hash
	var built *thunder.Bundle
	for _, m6id := range m6ids {
		info, err := bundles.get(ctx, m6id)
		if err != nil {
			return nil, err
		}
		if info.Known == nil {
			return nil, fmt.Errorf("bundle %s spent outputs, but the node does not know it",
				chain.BitcoinHash(m6id))
		}
		match, err := info.Known.CommitsToHeight(height)
		if err != nil {
			return nil, fmt.Errorf("bundle %s: %w", chain.BitcoinHash(m6id), err)
		}
		if !match {
			continue
		}
		if built != nil {
			return nil, fmt.Errorf("bundles %s and %s both commit to height %d",
				chain.BitcoinHash(builtID), chain.BitcoinHash(m6id), height)
		}
		builtID, built = m6id, info.Known
	}
	if built == nil {
		return nil, nil
	}

	out := make([]chain.BundleSpend, 0, len(built.SpendUtxos))
	for _, spent := range built.SpendUtxos {
		if _, ok := candidates[string(spent.OutPoint.Key())]; !ok {
			return nil, fmt.Errorf("bundle %s spends %s, which is not an unspent withdrawal at height %d",
				chain.BitcoinHash(builtID), spent.OutPoint, height)
		}
		out = append(out, chain.BundleSpend{OutPoint: spent.OutPoint, M6id: chain.BitcoinHash(builtID)})
	}
	return out, nil
}

// withdrawalCandidates lists the withdrawal outputs unspent after this block's
// transactions, keyed on the outpoint key. These are what a bundle can spend.
func (s ThunderSource) withdrawalCandidates(
	ctx context.Context, st thunderStore, block *chain.Block, blockIndex chain.BlockIndex,
) (map[string]chain.Address, error) {
	held, err := st.UnspentWithdrawals(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]chain.Address, len(held))
	for _, w := range held {
		out[string(w.OutPoint.Key())] = w.Address
	}

	add := func(outpoint chain.OutPoint, output chain.Output) error {
		content, err := s.Decoder.DecodeContent(output.Content)
		if err != nil {
			return fmt.Errorf("output %s: %w", outpoint, err)
		}
		if content.Type == "withdrawal" {
			out[string(outpoint.Key())] = output.Address
		}
		return nil
	}
	for _, ret := range blockIndex.BundleReturns {
		if err := add(ret.OutPoint, ret.Output); err != nil {
			return nil, err
		}
	}
	coinbase := block.CoinbaseSource()
	for vout, output := range block.Body.Coinbase.Outputs {
		outpoint := chain.OutPoint{Kind: chain.KindCoinbase, Source: coinbase, Vout: uint32(vout)}
		if err := add(outpoint, output); err != nil {
			return nil, err
		}
	}
	for i, tx := range block.Body.Transactions {
		for _, input := range tx.Inputs {
			delete(out, string(input.OutPoint.Key()))
		}
		for vout, output := range tx.Outputs {
			outpoint := chain.OutPoint{Kind: chain.KindRegular, Source: blockIndex.Txs[i].Txid, Vout: uint32(vout)}
			if err := add(outpoint, output); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// bundleReader reads each bundle from the node once per block.
type bundleReader struct {
	node  thunder.Caller
	known map[chain.Hash]*thunder.BundleInfo
}

// get reads one bundle. A bundle the node does not know at all is an error,
// because the node itself rejects an event for one.
func (b *bundleReader) get(ctx context.Context, m6id chain.Hash) (*thunder.BundleInfo, error) {
	if info, ok := b.known[m6id]; ok {
		return info, nil
	}
	info, err := thunder.GetBundle(ctx, b.node, chain.BitcoinHash(m6id))
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("the node does not know bundle %s", chain.BitcoinHash(m6id))
	}
	b.known[m6id] = info
	return info, nil
}

// ThunderMempool reads the transactions a thunder node would put in its next
// block. The template carries no encoding, so this index writes it.
type ThunderMempool struct{}

func (ThunderMempool) ReadMempool(ctx context.Context, node *chain.Node) ([]chain.MempoolTx, error) {
	txs, err := thunder.BlockTemplate(ctx, node)
	if err != nil {
		return nil, err
	}
	out := make([]chain.MempoolTx, 0, len(txs))
	for i, tx := range txs {
		raw, err := thunder.EncodeTransaction(tx)
		if err != nil {
			return nil, fmt.Errorf("encode template transaction %d: %w", i, err)
		}
		out = append(out, chain.MempoolTx{
			TxInfo: chain.TxInfo{Txid: thunder.Txid(raw), Size: uint64(len(raw)), Raw: raw},
			Tx:     tx,
		})
	}
	return out, nil
}
