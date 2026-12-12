package thunder

import (
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"lukechampine.com/blake3"

	"github.com/octobocto/drivechain-esplora/internal/chain"
)

// Txid is the blake3 digest of the canonical encoding of a transaction.
func Txid(canonical []byte) chain.Hash { return chain.Hash(blake3.Sum256(canonical)) }

// EncodeTransaction writes the borsh encoding the node hashes into a txid. The
// utreexo proof is not part of it.
func EncodeTransaction(tx chain.Transaction) ([]byte, error) {
	out := binary.LittleEndian.AppendUint32(nil, uint32(len(tx.Inputs)))
	for i, input := range tx.Inputs {
		var err error
		if out, err = appendOutPoint(out, input.OutPoint); err != nil {
			return nil, fmt.Errorf("input %d: %w", i, err)
		}
		if len(input.LeafHash) != 32 {
			return nil, fmt.Errorf("input %d has a %d byte leaf hash, want 32", i, len(input.LeafHash))
		}
		out = append(out, input.LeafHash...)
	}
	out = binary.LittleEndian.AppendUint32(out, uint32(len(tx.Outputs)))
	for i, output := range tx.Outputs {
		var err error
		if out, err = appendOutput(out, output); err != nil {
			return nil, fmt.Errorf("output %d: %w", i, err)
		}
	}
	return out, nil
}

// EncodeOutPoints writes the borsh encoding of a list of outpoints.
func EncodeOutPoints(outpoints []chain.OutPoint) ([]byte, error) {
	out := binary.LittleEndian.AppendUint32(nil, uint32(len(outpoints)))
	for _, outpoint := range outpoints {
		var err error
		if out, err = appendOutPoint(out, outpoint); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func appendOutPoint(out []byte, o chain.OutPoint) ([]byte, error) {
	switch o.Kind {
	case chain.KindRegular, chain.KindCoinbase, chain.KindDeposit:
		out = append(out, byte(o.Kind))
		out = append(out, o.Source[:]...)
		return binary.LittleEndian.AppendUint32(out, o.Vout), nil
	case chain.KindUnsuccessfulWithdrawal:
		out = append(out, 3)
		out = append(out, o.Source[:]...)
		out = binary.LittleEndian.AppendUint32(out, o.Height)
		return binary.LittleEndian.AppendUint32(out, o.Vout), nil
	default:
		return nil, fmt.Errorf("thunder has no %s outpoint", o.Kind)
	}
}

func appendOutput(out []byte, o chain.Output) ([]byte, error) {
	out = append(out, o.Address[:]...)
	var c content
	if err := json.Unmarshal(o.Content, &c); err != nil {
		return nil, fmt.Errorf("decode thunder output content: %w", err)
	}
	switch {
	case c.Value != nil:
		out = append(out, 0)
		return binary.LittleEndian.AppendUint64(out, *c.Value), nil
	case c.Withdrawal != nil:
		spk, err := scriptPubKey(c.Withdrawal.MainAddress)
		if err != nil {
			return nil, err
		}
		out = append(out, 1)
		out = binary.LittleEndian.AppendUint64(out, max(c.Withdrawal.Value, c.Withdrawal.ValueSats))
		out = binary.LittleEndian.AppendUint64(out, max(c.Withdrawal.MainFee, c.Withdrawal.MainFeeSats))
		out = binary.LittleEndian.AppendUint32(out, uint32(len(spk)))
		return append(out, spk...), nil
	default:
		return nil, fmt.Errorf("thunder output content %s names no known variant", o.Content)
	}
}

// addressNetworks are the networks a mainchain address may name. The node
// reads an address without a network check, so any of them is valid.
var addressNetworks = []*chaincfg.Params{
	&chaincfg.MainNetParams,
	&chaincfg.TestNet3Params,
	&chaincfg.SigNetParams,
	&chaincfg.RegressionNetParams,
}

// scriptPubKey returns the output script that a mainchain address pays to.
func scriptPubKey(address string) ([]byte, error) {
	for _, params := range addressNetworks {
		decoded, err := btcutil.DecodeAddress(address, params)
		if err != nil || !decoded.IsForNet(params) {
			continue
		}
		return txscript.PayToAddrScript(decoded)
	}
	return nil, fmt.Errorf("mainchain address %q is not one this index can read", address)
}
