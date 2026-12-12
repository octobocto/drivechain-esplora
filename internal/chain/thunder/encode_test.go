package thunder

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/octobocto/drivechain-esplora/internal/chain"
)

func readJSON(t *testing.T, path string, out any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

func readVerboseBlock(t *testing.T, name string) VerboseBlock {
	t.Helper()
	var answer struct {
		Result VerboseBlock `json:"result"`
	}
	readJSON(t, "../testdata/"+name, &answer)
	return answer.Result
}

// Signet block 692 spends output 1 of the one transaction in block 691, so the
// node itself names the txid of that transaction.
func TestTxidIsTheDigestOfTheCanonicalBytes(t *testing.T) {
	first := readVerboseBlock(t, "thunder_upstream_block_691.json")
	second := readVerboseBlock(t, "thunder_upstream_block_692.json")

	got := Txid(first.Canonical[0])
	spent := second.Block.Body.Transactions[0].Inputs[0].OutPoint
	if spent.Kind != chain.KindRegular || spent.Vout != 1 {
		t.Fatalf("block 692 spends %s, want a regular output 1", spent)
	}
	if got != spent.Source {
		t.Errorf("txid = %s, want %s, which block 692 spends", got, spent.Source)
	}
}

func TestEncodeTransactionMatchesTheNode(t *testing.T) {
	for _, name := range []string{"thunder_upstream_block_691.json", "thunder_upstream_block_692.json"} {
		block := readVerboseBlock(t, name)
		for i, tx := range block.Block.Body.Transactions {
			got, err := EncodeTransaction(tx)
			if err != nil {
				t.Fatalf("%s transaction %d: %v", name, i, err)
			}
			if !bytes.Equal(got, block.Canonical[i]) {
				t.Errorf("%s transaction %d encodes as %x, want %x", name, i, got, []byte(block.Canonical[i]))
			}
		}
	}
}

// The node wrote this transaction. Its withdrawals pay to a taproot and to a
// legacy address, so the encoding holds each output script.
func TestEncodeTransactionWritesWithdrawalScripts(t *testing.T) {
	var golden struct {
		Tx             chain.Transaction `json:"tx"`
		CanonicalBytes string            `json:"canonical_bytes"`
		Txid           string            `json:"txid"`
	}
	readJSON(t, "testdata/withdrawal_transaction.json", &golden)

	got, err := EncodeTransaction(golden.Tx)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if hex.EncodeToString(got) != golden.CanonicalBytes {
		t.Errorf("encoding = %x, want %s", got, golden.CanonicalBytes)
	}
	if txid := Txid(got); txid.String() != golden.Txid {
		t.Errorf("txid = %s, want %s", txid, golden.Txid)
	}
}

func TestEncodeTransactionRejectsAnUnknownAddress(t *testing.T) {
	tx := chain.Transaction{Outputs: []chain.Output{{
		Content: json.RawMessage(`{"Withdrawal":{"value":1,"main_fee":1,"main_address":"not an address"}}`),
	}}}
	if _, err := EncodeTransaction(tx); err == nil {
		t.Fatal("encode succeeded, want an error for an address with no script")
	}
}

func TestDepositAddressFallsBackToAllZeros(t *testing.T) {
	valid, err := chain.ParseAddress("2WAiGF8cCqHpN6teu3H3XFGyuXJP")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cases := []struct {
		name string
		raw  []byte
		want chain.Address
	}{
		{"base58 address", []byte("2WAiGF8cCqHpN6teu3H3XFGyuXJP"), valid},
		{"mainchain address", []byte("bc1q75v4um0k9xyadyj4pt02esq5ghefj8za9qsz8j"), chain.Address{}},
		{"ethereum address", []byte("0x9531bDE2110e476499DC5faa251ee406354467cB"), chain.Address{}},
		{"short base58", []byte("2WAiGF8cCq"), chain.Address{}},
		{"empty", nil, chain.Address{}},
		{"not utf-8", []byte{0xff, 0xfe, '2', 'W'}, chain.Address{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := DepositAddress(c.raw); got != c.want {
				t.Errorf("address = %s, want %s", got, c.want)
			}
		})
	}
}

// The node built this bundle at height 77. It spends a regular, a deposit and
// an unsuccessful withdrawal output, so the commitment covers each outpoint
// kind.
func TestBundleCommitsToTheHeightThatBuiltIt(t *testing.T) {
	var answer struct {
		Result struct {
			Info BundleInfo `json:"info"`
		} `json:"result"`
	}
	readJSON(t, "testdata/withdrawal_bundle.json", &answer)
	bundle := answer.Result.Info.Known
	if bundle == nil {
		t.Fatal("bundle is not known")
	}
	if len(bundle.SpendUtxos) != 3 {
		t.Fatalf("bundle spends %d outputs, want 3", len(bundle.SpendUtxos))
	}

	for height, want := range map[uint32]bool{76: false, 77: true, 78: false} {
		got, err := bundle.CommitsToHeight(height)
		if err != nil {
			t.Fatalf("height %d: %v", height, err)
		}
		if got != want {
			t.Errorf("commits to height %d = %t, want %t", height, got, want)
		}
	}
}

func TestBundleInfoReadsEachVariant(t *testing.T) {
	for raw, want := range map[string]BundleInfo{
		`"Unknown"`: {},
		`{"UnknownConfirmed":{"spend_utxos":[]}}`: {UnknownConfirmed: true},
	} {
		var got BundleInfo
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		if got.Known != nil || got.UnknownConfirmed != want.UnknownConfirmed {
			t.Errorf("%s decodes as %+v, want %+v", raw, got, want)
		}
	}
}
