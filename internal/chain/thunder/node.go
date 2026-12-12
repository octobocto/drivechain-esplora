package thunder

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"lukechampine.com/blake3"

	"github.com/octobocto/drivechain-esplora/internal/chain"
)

// Caller runs one JSON-RPC method against a thunder node.
type Caller interface {
	Call(ctx context.Context, method string, params any, out any) error
}

// VerboseBlock is a block with the canonical encoding of each transaction.
type VerboseBlock struct {
	Block chain.Block
	// Canonical holds the encoding of each body transaction, in body order.
	Canonical []chain.Bytes
}

func (b *VerboseBlock) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &b.Block); err != nil {
		return err
	}
	var wire struct {
		Body struct {
			Transactions []struct {
				CanonicalBytes chain.Bytes `json:"canonical_bytes"`
			} `json:"transactions"`
		} `json:"body"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("decode canonical bytes: %w", err)
	}
	b.Canonical = make([]chain.Bytes, len(wire.Body.Transactions))
	for i, tx := range wire.Body.Transactions {
		if tx.CanonicalBytes == nil {
			return fmt.Errorf("transaction %d has no canonical bytes", i)
		}
		b.Canonical[i] = tx.CanonicalBytes
	}
	return nil
}

// GetVerboseBlock reads one block with the encoding of each transaction, or
// nil when the node holds no such header.
func GetVerboseBlock(ctx context.Context, node Caller, hash chain.Hash) (*VerboseBlock, error) {
	var block *VerboseBlock
	if err := node.Call(ctx, "get_block", []any{hash, true}, &block); err != nil {
		return nil, fmt.Errorf("get block %s: %w", hash, err)
	}
	return block, nil
}

// BlockTemplate reads the transactions the node would put in its next block.
func BlockTemplate(ctx context.Context, node Caller) ([]chain.Transaction, error) {
	var template struct {
		Block chain.Block `json:"block"`
	}
	if err := node.Call(ctx, "get_block_template", nil, &template); err != nil {
		return nil, fmt.Errorf("get block template: %w", err)
	}
	return template.Block.Body.Transactions, nil
}

// Stxo is one spent output and what spent it.
type Stxo struct {
	OutPoint chain.OutPoint
	InPoint  chain.InPoint
}

// Stxos lists every spent output that pays to one of the addresses.
func Stxos(ctx context.Context, node Caller, addresses []chain.Address) ([]Stxo, error) {
	var wire []struct {
		OutPoint chain.OutPoint `json:"outpoint"`
		Output   struct {
			InPoint chain.InPoint `json:"inpoint"`
		} `json:"output"`
	}
	if err := node.Call(ctx, "get_stxos", []any{addresses}, &wire); err != nil {
		return nil, fmt.Errorf("get spent outputs: %w", err)
	}
	out := make([]Stxo, len(wire))
	for i, w := range wire {
		out[i] = Stxo{OutPoint: w.OutPoint, InPoint: w.Output.InPoint}
	}
	return out, nil
}

// PointedOutput is one output with the outpoint it sits at.
type PointedOutput struct {
	OutPoint chain.OutPoint
	Output   chain.Output
}

func (p *PointedOutput) UnmarshalJSON(data []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil {
		return fmt.Errorf("decode bundle output: %w", err)
	}
	if len(pair) != 2 {
		return fmt.Errorf("bundle output has %d elements, want 2", len(pair))
	}
	if err := json.Unmarshal(pair[0], &p.OutPoint); err != nil {
		return fmt.Errorf("decode bundle outpoint: %w", err)
	}
	if err := json.Unmarshal(pair[1], &p.Output); err != nil {
		return fmt.Errorf("decode bundle output: %w", err)
	}
	return nil
}

// Bundle is a withdrawal bundle the node built itself.
type Bundle struct {
	// SpendUtxos are the outputs the bundle spends, in the node's outpoint
	// order. A failed or dropped bundle creates them again in this order.
	SpendUtxos []PointedOutput `json:"spend_utxos"`
	Tx         struct {
		Output []struct {
			ScriptPubKey string `json:"script_pubkey"`
		} `json:"output"`
	} `json:"tx"`
}

// BundleInfo is what the node knows of one bundle. Known is nil for a bundle
// another node built.
type BundleInfo struct {
	Known *Bundle
	// UnknownConfirmed marks an unknown bundle that the mainchain paid out.
	UnknownConfirmed bool
}

func (b *BundleInfo) UnmarshalJSON(data []byte) error {
	tag, payload, err := chain.Variant(data)
	if err != nil {
		return fmt.Errorf("decode bundle info: %w", err)
	}
	*b = BundleInfo{}
	switch tag {
	case "Known":
		b.Known = &Bundle{}
		if err := json.Unmarshal(payload, b.Known); err != nil {
			return fmt.Errorf("decode known bundle: %w", err)
		}
	case "Unknown":
	case "UnknownConfirmed":
		b.UnknownConfirmed = true
	default:
		return fmt.Errorf("bundle info names unknown variant %q", tag)
	}
	return nil
}

// GetBundle reads what the node knows of one bundle, or nil when it knows
// nothing.
func GetBundle(ctx context.Context, node Caller, m6id chain.BitcoinHash) (*BundleInfo, error) {
	var resp *struct {
		Info BundleInfo `json:"info"`
	}
	if err := node.Call(ctx, "get_withdrawal_bundle", []any{m6id}, &resp); err != nil {
		return nil, fmt.Errorf("get withdrawal bundle %s: %w", m6id, err)
	}
	if resp == nil {
		return nil, nil
	}
	return &resp.Info, nil
}

// CommitsToHeight reports whether the node built the bundle at one sidechain
// height. The second bundle output commits to the spent outpoints and that
// height.
func (b *Bundle) CommitsToHeight(height uint32) (bool, error) {
	if len(b.Tx.Output) < 2 {
		return false, fmt.Errorf("bundle has %d outputs, want at least 2", len(b.Tx.Output))
	}
	script, err := hex.DecodeString(b.Tx.Output[1].ScriptPubKey)
	if err != nil {
		return false, fmt.Errorf("decode bundle commitment script: %w", err)
	}
	// OP_RETURN, then a push of 32 bytes.
	if len(script) != 34 || script[0] != 0x6a || script[1] != 0x20 {
		return false, fmt.Errorf("bundle commitment script %x is not a 32 byte OP_RETURN", script)
	}
	outpoints := make([]chain.OutPoint, 0, len(b.SpendUtxos)+1)
	for _, spent := range b.SpendUtxos {
		outpoints = append(outpoints, spent.OutPoint)
	}
	outpoints = append(outpoints, chain.OutPoint{Kind: chain.KindRegular, Vout: height})
	encoded, err := EncodeOutPoints(outpoints)
	if err != nil {
		return false, err
	}
	commitment := blake3.Sum256(encoded)
	return bytes.Equal(script[2:], commitment[:]), nil
}
