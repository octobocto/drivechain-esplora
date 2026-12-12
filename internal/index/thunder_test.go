package index

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"lukechampine.com/blake3"

	"github.com/octobocto/drivechain-esplora/internal/chain"
	"github.com/octobocto/drivechain-esplora/internal/chain/thunder"
	"github.com/octobocto/drivechain-esplora/internal/mainchain"
	"github.com/octobocto/drivechain-esplora/internal/store"
)

// fakeThunderNode answers the thunder RPCs from fixed JSON.
type fakeThunderNode struct {
	block   json.RawMessage
	bundles map[chain.Hash]json.RawMessage
	stxos   json.RawMessage
	calls   []string
}

func (f *fakeThunderNode) Call(_ context.Context, method string, params any, out any) error {
	f.calls = append(f.calls, method)
	answer := json.RawMessage("null")
	switch method {
	case "get_block":
		answer = f.block
	case "get_withdrawal_bundle":
		m6id := params.([]any)[0].(chain.BitcoinHash)
		if bundle, ok := f.bundles[chain.Hash(m6id)]; ok {
			answer = bundle
		}
	case "get_stxos":
		if f.stxos != nil {
			answer = f.stxos
		} else {
			answer = json.RawMessage("[]")
		}
	default:
		return fmt.Errorf("unexpected method %s", method)
	}
	return json.Unmarshal(answer, out)
}

// fakeThunderStore holds the index rows ThunderSource reads.
type fakeThunderStore struct {
	blocks      map[uint32]store.BlockRow
	withdrawals []store.WithdrawalOutput
	built       map[uint32][]chain.Hash
	returned    map[chain.Hash]bool
	builtAsked  []uint32
}

func (f *fakeThunderStore) BlockAtHeight(_ context.Context, height uint32) (store.BlockRow, error) {
	row, ok := f.blocks[height]
	if !ok {
		return store.BlockRow{}, fmt.Errorf("no block at height %d", height)
	}
	return row, nil
}

func (f *fakeThunderStore) UnspentWithdrawals(context.Context) ([]store.WithdrawalOutput, error) {
	return f.withdrawals, nil
}

func (f *fakeThunderStore) BundlesBuiltAt(_ context.Context, height uint32) ([]chain.Hash, error) {
	f.builtAsked = append(f.builtAsked, height)
	return f.built[height], nil
}

func (f *fakeThunderStore) BundleReturned(_ context.Context, m6id chain.Hash) (bool, error) {
	return f.returned[m6id], nil
}

type pegCall struct {
	start *string
	end   string
}

// fakePeg answers each range from a map keyed on "start..end".
type fakePeg struct {
	answers map[string][]mainchain.PegBlock
	calls   []pegCall
}

func pegKey(start *string, end string) string {
	if start == nil {
		return "genesis.." + end
	}
	return *start + ".." + end
}

func (f *fakePeg) TwoWayPegData(_ context.Context, slot uint32, start *string, end string) ([]mainchain.PegBlock, error) {
	if slot != 9 {
		return nil, fmt.Errorf("slot %d, want 9", slot)
	}
	f.calls = append(f.calls, pegCall{start: start, end: end})
	return f.answers[pegKey(start, end)], nil
}

func mainHash(b byte) chain.BitcoinHash {
	var h chain.BitcoinHash
	for i := range h {
		h[i] = b
	}
	return h
}

// chainMain is the mainchain block that the indexed block at height n-1
// names.
func chainMain(n uint32) chain.BitcoinHash {
	h := mainHash(0xcc)
	binary.LittleEndian.PutUint32(h[:4], n)
	return h
}

// chainHash is the hash of the indexed block at one height.
func chainHash(height uint32) chain.Hash {
	h := hash(0xdd)
	binary.LittleEndian.PutUint32(h[:4], height)
	return h
}

// verboseBlockJSON writes a block the way get_block answers with verbose set.
func verboseBlockJSON(t *testing.T, header chain.Header, coinbase []chain.Output, txs []chain.Transaction) json.RawMessage {
	t.Helper()
	var verboseTxs []map[string]any
	for _, tx := range txs {
		raw, err := json.Marshal(tx)
		if err != nil {
			t.Fatalf("encode transaction: %v", err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("decode transaction: %v", err)
		}
		canonical, err := thunder.EncodeTransaction(tx)
		if err != nil {
			t.Fatalf("encode canonical bytes: %v", err)
		}
		fields["canonical_bytes"] = hex.EncodeToString(canonical)
		verboseTxs = append(verboseTxs, fields)
	}
	if coinbase == nil {
		coinbase = []chain.Output{}
	}
	if verboseTxs == nil {
		verboseTxs = []map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{
		"header": header,
		"body": map[string]any{
			"coinbase":       map[string]any{"memo": []int{}, "outputs": coinbase},
			"transactions":   verboseTxs,
			"authorizations": []any{},
		},
	})
	if err != nil {
		t.Fatalf("encode block: %v", err)
	}
	return raw
}

func withdrawalContent(value, fee uint64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"Withdrawal":{"value":%d,"main_fee":%d,"main_address":"bc1qsh7nudnwx7qv6ejt0x0qzumwcpp0xaf0k83axs"}}`,
		value, fee))
}

// knownBundleJSON writes a get_withdrawal_bundle answer for a bundle the node
// built at height.
func knownBundleJSON(t *testing.T, height uint32, spends []thunder.PointedOutput) json.RawMessage {
	t.Helper()
	outpoints := make([]chain.OutPoint, 0, len(spends)+1)
	pairs := make([][2]any, 0, len(spends))
	for _, spent := range spends {
		outpoints = append(outpoints, spent.OutPoint)
		pairs = append(pairs, [2]any{spent.OutPoint, spent.Output})
	}
	outpoints = append(outpoints, chain.OutPoint{Kind: chain.KindRegular, Vout: height})
	encoded, err := thunder.EncodeOutPoints(outpoints)
	if err != nil {
		t.Fatalf("encode outpoints: %v", err)
	}
	commitment := blake3.Sum256(encoded)
	raw, err := json.Marshal(map[string]any{
		"info": map[string]any{"Known": map[string]any{
			"spend_utxos": pairs,
			"tx": map[string]any{
				"version": 2, "lock_time": 0, "input": []any{},
				"output": []map[string]any{
					{"value": 0, "script_pubkey": "6a080000000000000226"},
					{"value": 0, "script_pubkey": "6a20" + hex.EncodeToString(commitment[:])},
				},
			},
		}},
		"status": "Pending",
	})
	if err != nil {
		t.Fatalf("encode bundle: %v", err)
	}
	return raw
}

func stxosJSON(t *testing.T, m6id chain.Hash, outpoints ...chain.OutPoint) json.RawMessage {
	t.Helper()
	var entries []map[string]any
	for _, outpoint := range outpoints {
		entries = append(entries, map[string]any{
			"outpoint": outpoint,
			"output": map[string]any{
				"output":  map[string]any{"address": addr(1), "content": withdrawalContent(1000, 250)},
				"inpoint": map[string]any{"Withdrawal": map[string]any{"m6id": chain.BitcoinHash(m6id)}},
			},
		})
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("encode stxos: %v", err)
	}
	return raw
}

func testSource(peg *fakePeg) ThunderSource {
	return ThunderSource{Peg: peg, Slot: 9, Decoder: thunder.Decoder{}}
}

// chainStore holds a block at every height below top.
func chainStore(top uint32) *fakeThunderStore {
	st := &fakeThunderStore{
		blocks:   map[uint32]store.BlockRow{},
		built:    map[uint32][]chain.Hash{},
		returned: map[chain.Hash]bool{},
	}
	for h := range top {
		st.blocks[h] = store.BlockRow{Height: h, Hash: chainHash(h), MainHash: chainMain(h + 1)}
	}
	return st
}

func headerAt(st *fakeThunderStore, height uint32, main chain.BitcoinHash) chain.Header {
	header := chain.Header{MerkleRoot: hash(0xee), PrevMainHash: main}
	if height > 0 {
		parent := st.blocks[height-1].Hash
		header.PrevSideHash = &parent
	}
	return header
}

// A block connects the events after its parent's mainchain block, up to and
// including its own. Genesis connects every event up to its own.
func TestThunderReadsThePegRangeOfEachBlock(t *testing.T) {
	st := chainStore(10)
	cases := []struct {
		name      string
		height    uint32
		wantStart *string
	}{
		{"genesis", 0, nil},
		{"block 7", 7, func() *string { s := chainMain(7).String(); return &s }()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			peg := &fakePeg{}
			node := &fakeThunderNode{block: verboseBlockJSON(t, headerAt(st, c.height, mainHash(0x99)), nil, nil)}

			if _, _, err := testSource(peg).read(context.Background(), node, st, c.height, hash(0x42)); err != nil {
				t.Fatalf("read: %v", err)
			}
			if len(peg.calls) == 0 {
				t.Fatal("read no peg events")
			}
			call := peg.calls[0]
			if call.end != mainHash(0x99).String() {
				t.Errorf("end = %s, want the block's own mainchain block", call.end)
			}
			if pegKey(call.start, "") != pegKey(c.wantStart, "") {
				t.Errorf("start = %s, want %s", pegKey(call.start, ""), pegKey(c.wantStart, ""))
			}
		})
	}
}

func TestThunderRejectsAParentTheIndexDoesNotHold(t *testing.T) {
	st := chainStore(5)
	header := headerAt(st, 5, mainHash(0x99))
	other := hash(0x77)
	header.PrevSideHash = &other
	node := &fakeThunderNode{block: verboseBlockJSON(t, header, nil, nil)}

	if _, _, err := testSource(&fakePeg{}).read(context.Background(), node, st, 5, hash(0x42)); err == nil {
		t.Fatal("read succeeded, want an error for a parent the index does not hold")
	}
}

// Signet block 691 holds one transaction. The index names it by the digest of
// the canonical bytes, and block 692 spends it by that txid.
func TestThunderNamesARealTransaction(t *testing.T) {
	raw, err := os.ReadFile("../chain/testdata/thunder_upstream_block_691.json")
	if err != nil {
		t.Fatalf("read block: %v", err)
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatalf("decode block: %v", err)
	}
	var header struct {
		Header chain.Header `json:"header"`
	}
	if err := json.Unmarshal(answer.Result, &header); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	st := chainStore(0)
	st.blocks[690] = store.BlockRow{Height: 690, Hash: *header.Header.PrevSideHash, MainHash: mainHash(1)}
	node := &fakeThunderNode{block: answer.Result}

	_, got, err := testSource(&fakePeg{}).read(context.Background(), node, st, 691, hash(0x42))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want, err := chain.ParseHash("b22863eaee85f0ac2a2dfa4a47d7bfbb580872fa2d6404c7033bf010b52e20ef")
	if err != nil {
		t.Fatalf("parse txid: %v", err)
	}
	if len(got.Txs) != 1 || got.Txs[0].Txid != want || got.Txs[0].Size != 135 || len(got.Txs[0].Raw) != 135 {
		t.Errorf("txs = %+v, want txid %s of 135 bytes", got.Txs, want)
	}
}

// Signet sidechain block 757 connects the deposit of mainchain block 926. It
// names a mainchain address, which the node credits to the all-zeros address.
func TestThunderCreditsAnUnreadableDepositAddressToAllZeros(t *testing.T) {
	st := chainStore(757)
	main := mainHash(0x99)
	peg := &fakePeg{answers: map[string][]mainchain.PegBlock{
		pegKey(func() *string { s := chainMain(757).String(); return &s }(), main.String()): {{
			Hash: "000001aaf3330b6865d5907a0ec271af99a20b9708ae08a07f8428f7eee3a198", Height: 926,
			Events: []mainchain.PegEvent{
				{Deposit: &mainchain.Deposit{
					Txid:      "f05f237808ec9472e9aa9f31f3f23c2af20830c73523af5da5c6b2d21ceb553c",
					Address:   []byte("bc1q75v4um0k9xyadyj4pt02esq5ghefj8za9qsz8j"),
					ValueSats: 100000000,
				}},
				{Deposit: &mainchain.Deposit{
					Txid:      "c98fe14e8a5f6b7bcf5b75e19985653c89d955bcd6a3fa2d8b169d0f32aef058",
					Vout:      2,
					Address:   []byte("2WAiGF8cCqHpN6teu3H3XFGyuXJP"),
					ValueSats: 5,
				}},
			},
		}},
	}}
	node := &fakeThunderNode{block: verboseBlockJSON(t, headerAt(st, 757, main), nil, nil)}

	_, got, err := testSource(peg).read(context.Background(), node, st, 757, hash(0x42))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got.Deposits) != 2 {
		t.Fatalf("deposits = %+v, want 2", got.Deposits)
	}
	zeros := got.Deposits[0]
	if zeros.OutPoint.String() != "deposit f05f237808ec9472e9aa9f31f3f23c2af20830c73523af5da5c6b2d21ceb553c 0" {
		t.Errorf("outpoint = %s, want the mainchain outpoint", zeros.OutPoint)
	}
	if zeros.Output.Address != (chain.Address{}) {
		t.Errorf("address = %s, want all zeros", zeros.Output.Address)
	}
	if string(zeros.Output.Content) != `{"Value":100000000}` {
		t.Errorf("content = %s, want a value of 100000000 sats", zeros.Output.Content)
	}
	if got.Deposits[1].Output.Address.String() != "2WAiGF8cCqHpN6teu3H3XFGyuXJP" || got.Deposits[1].OutPoint.Vout != 2 {
		t.Errorf("second deposit = %+v, want the readable address at vout 2", got.Deposits[1])
	}
}

func bundleOutputs() []thunder.PointedOutput {
	return []thunder.PointedOutput{
		{
			OutPoint: chain.OutPoint{Kind: chain.KindRegular, Source: hash(0x44), Vout: 1},
			Output:   chain.Output{Address: addr(1), Content: withdrawalContent(1000, 250)},
		},
		{
			OutPoint: chain.OutPoint{Kind: chain.KindDeposit, Source: hash(0x45), Vout: 0},
			Output:   chain.Output{Address: addr(2), Content: withdrawalContent(2000, 0)},
		},
	}
}

// A failed bundle the node built creates each spent output again at this
// height, in the bundle's order. The node does that one time only.
func TestThunderReturnsTheOutputsOfAFailedBundle(t *testing.T) {
	m6id := hash(0x66)
	failed := mainchain.PegBlock{Hash: "aa", Height: 50, Events: []mainchain.PegEvent{
		{Bundle: &mainchain.BundleEvent{M6id: m6id, Status: mainchain.BundleFailed}},
		{Bundle: &mainchain.BundleEvent{M6id: m6id, Status: mainchain.BundleFailed}},
	}}
	cases := []struct {
		name        string
		returned    bool
		bundle      json.RawMessage
		wantReturns int
	}{
		{"known bundle", false, knownBundleJSON(t, 3, bundleOutputs()), 2},
		{"already returned", true, knownBundleJSON(t, 3, bundleOutputs()), 0},
		{"unknown bundle", false, json.RawMessage(`{"info":"Unknown","status":"Submitted"}`), 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := chainStore(20)
			st.returned[m6id] = c.returned
			main := mainHash(0x99)
			start := chainMain(20).String()
			peg := &fakePeg{answers: map[string][]mainchain.PegBlock{pegKey(&start, main.String()): {failed}}}
			node := &fakeThunderNode{
				block:   verboseBlockJSON(t, headerAt(st, 20, main), nil, nil),
				bundles: map[chain.Hash]json.RawMessage{m6id: c.bundle},
			}

			_, got, err := testSource(peg).read(context.Background(), node, st, 20, hash(0x42))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if len(got.BundleReturns) != c.wantReturns {
				t.Fatalf("returns = %+v, want %d", got.BundleReturns, c.wantReturns)
			}
			for vout, ret := range got.BundleReturns {
				want := chain.OutPoint{Kind: chain.KindUnsuccessfulWithdrawal, Source: m6id, Height: 20, Vout: uint32(vout)}
				if ret.OutPoint != want {
					t.Errorf("return %d outpoint = %s, want %s", vout, ret.OutPoint, want)
				}
				if ret.Output.Address != bundleOutputs()[vout].Output.Address {
					t.Errorf("return %d pays %s, want %s", vout, ret.Output.Address, bundleOutputs()[vout].Output.Address)
				}
			}
		})
	}
}

func TestThunderRejectsAFailedBundleTheNodeDoesNotKnow(t *testing.T) {
	st := chainStore(20)
	main := mainHash(0x99)
	start := chainMain(20).String()
	peg := &fakePeg{answers: map[string][]mainchain.PegBlock{pegKey(&start, main.String()): {{
		Hash: "aa", Events: []mainchain.PegEvent{
			{Bundle: &mainchain.BundleEvent{M6id: hash(0x66), Status: mainchain.BundleFailed}},
		},
	}}}}
	node := &fakeThunderNode{block: verboseBlockJSON(t, headerAt(st, 20, main), nil, nil)}

	if _, _, err := testSource(peg).read(context.Background(), node, st, 20, hash(0x42)); err == nil {
		t.Fatal("read succeeded, want an error for a bundle the node does not know")
	}
}

func TestThunderRejectsAnUnknownBundleThatPaidOut(t *testing.T) {
	st := chainStore(20)
	main := mainHash(0x99)
	start := chainMain(20).String()
	peg := &fakePeg{answers: map[string][]mainchain.PegBlock{pegKey(&start, main.String()): {{
		Hash: "aa", Events: []mainchain.PegEvent{
			{Bundle: &mainchain.BundleEvent{M6id: hash(0x66), Status: mainchain.BundleSucceeded}},
		},
	}}}}
	node := &fakeThunderNode{
		block:   verboseBlockJSON(t, headerAt(st, 20, main), nil, nil),
		bundles: map[chain.Hash]json.RawMessage{hash(0x66): json.RawMessage(`{"info":{"UnknownConfirmed":{}},"status":"Confirmed"}`)},
	}

	if _, _, err := testSource(peg).read(context.Background(), node, st, 20, hash(0x42)); err == nil {
		t.Fatal("read succeeded, want an error for an unknown bundle that paid out")
	}
}

// The node drops a bundle that the mainchain did not take within
// bundleFailureGap blocks, and creates its outputs again at that height.
func TestThunderDropsABundleAfterTheGap(t *testing.T) {
	const builtAt, height = 30, 30 + bundleFailureGap
	m6id := hash(0x66)
	main := mainHash(0x99)
	gapStart := chainMain(builtAt + 1).String()
	submitted := mainchain.PegBlock{Hash: "bb", Events: []mainchain.PegEvent{
		{Bundle: &mainchain.BundleEvent{M6id: m6id, Status: mainchain.BundleSubmitted}},
	}}
	cases := []struct {
		name      string
		gapEvents []mainchain.PegBlock
		wantDrop  bool
	}{
		{"not submitted", nil, true},
		{"submitted in the gap", []mainchain.PegBlock{submitted}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := chainStore(height)
			st.built[builtAt] = []chain.Hash{m6id}
			peg := &fakePeg{answers: map[string][]mainchain.PegBlock{pegKey(&gapStart, main.String()): c.gapEvents}}
			node := &fakeThunderNode{
				block:   verboseBlockJSON(t, headerAt(st, height, main), nil, nil),
				bundles: map[chain.Hash]json.RawMessage{m6id: knownBundleJSON(t, builtAt, bundleOutputs())},
			}

			_, got, err := testSource(peg).read(context.Background(), node, st, height, hash(0x42))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if len(st.builtAsked) != 1 || st.builtAsked[0] != builtAt {
				t.Errorf("asked for bundles built at %v, want only %d", st.builtAsked, builtAt)
			}
			if !c.wantDrop {
				if len(got.BundleReturns) != 0 {
					t.Errorf("returns = %+v, want none", got.BundleReturns)
				}
				return
			}
			if len(got.BundleReturns) != 2 {
				t.Fatalf("returns = %+v, want 2", got.BundleReturns)
			}
			for vout, ret := range got.BundleReturns {
				want := chain.OutPoint{Kind: chain.KindUnsuccessfulWithdrawal, Source: m6id, Height: height, Vout: uint32(vout)}
				if ret.OutPoint != want {
					t.Errorf("return %d outpoint = %s, want %s", vout, ret.OutPoint, want)
				}
			}
		})
	}
}

// A bundle spends its outputs at the height it commits to. The node names the
// bundle of each spent output, and an earlier block leaves them alone.
func TestThunderAttributesBundleSpendsToTheHeightThatBuiltThem(t *testing.T) {
	m6id := hash(0x66)
	spends := bundleOutputs()
	const builtAt = 40
	for _, height := range []uint32{builtAt - 1, builtAt} {
		t.Run(fmt.Sprintf("height %d", height), func(t *testing.T) {
			st := chainStore(height)
			for _, spent := range spends {
				st.withdrawals = append(st.withdrawals, store.WithdrawalOutput{OutPoint: spent.OutPoint, Address: spent.Output.Address})
			}
			node := &fakeThunderNode{
				block:   verboseBlockJSON(t, headerAt(st, height, mainHash(0x99)), nil, nil),
				bundles: map[chain.Hash]json.RawMessage{m6id: knownBundleJSON(t, builtAt, spends)},
				stxos:   stxosJSON(t, m6id, spends[0].OutPoint, spends[1].OutPoint),
			}

			_, got, err := testSource(&fakePeg{}).read(context.Background(), node, st, height, hash(0x42))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if height != builtAt {
				if len(got.BundleSpends) != 0 {
					t.Errorf("spends = %+v, want none before the bundle", got.BundleSpends)
				}
				return
			}
			if len(got.BundleSpends) != 2 {
				t.Fatalf("spends = %+v, want 2", got.BundleSpends)
			}
			for i, spend := range got.BundleSpends {
				if spend.OutPoint != spends[i].OutPoint || spend.M6id != chain.BitcoinHash(m6id) {
					t.Errorf("spend %d = %+v, want %s by %s", i, spend, spends[i].OutPoint, chain.BitcoinHash(m6id))
				}
			}
		})
	}
}

// A transaction in the block can spend a withdrawal output before the node
// builds a bundle, so that output is no longer one a bundle can spend.
func TestThunderRejectsABundleThatSpendsAnOutputTheBlockSpent(t *testing.T) {
	m6id := hash(0x66)
	spends := bundleOutputs()
	const height = 40
	st := chainStore(height)
	for _, spent := range spends {
		st.withdrawals = append(st.withdrawals, store.WithdrawalOutput{OutPoint: spent.OutPoint, Address: spent.Output.Address})
	}
	cancel := chain.Transaction{
		Inputs:  []chain.Input{{OutPoint: spends[1].OutPoint, LeafHash: make(chain.Bytes, 32)}},
		Outputs: []chain.Output{{Address: addr(2), Content: value(2000)}},
	}
	node := &fakeThunderNode{
		block:   verboseBlockJSON(t, headerAt(st, height, mainHash(0x99)), nil, []chain.Transaction{cancel}),
		bundles: map[chain.Hash]json.RawMessage{m6id: knownBundleJSON(t, height, spends)},
		stxos:   stxosJSON(t, m6id, spends[0].OutPoint),
	}

	if _, _, err := testSource(&fakePeg{}).read(context.Background(), node, st, height, hash(0x42)); err == nil {
		t.Fatal("read succeeded, want an error for a bundle that spends a spent output")
	}
}

// With no withdrawal output to spend, the source asks the node nothing about
// bundles.
func TestThunderSkipsBundleReadsWithNoWithdrawals(t *testing.T) {
	st := chainStore(12)
	node := &fakeThunderNode{block: verboseBlockJSON(t, headerAt(st, 12, mainHash(0x99)), nil, nil)}

	if _, _, err := testSource(&fakePeg{}).read(context.Background(), node, st, 12, hash(0x42)); err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(node.calls) != 1 || node.calls[0] != "get_block" {
		t.Errorf("calls = %v, want only get_block", node.calls)
	}
}

// templateNode answers get_block_template with one transaction.
type templateNode struct{ tx json.RawMessage }

func (n templateNode) URL() string { return "template" }

func (n templateNode) Call(_ context.Context, method string, _ any, out any) error {
	if method != "get_block_template" {
		return fmt.Errorf("unexpected method %s", method)
	}
	answer := fmt.Sprintf(`{"critical_hash":"00","fees_sats":0,"block":{"header":{"merkle_root":"%s","prev_side_hash":null,"prev_main_hash":"%s"},
		"body":{"coinbase":{"memo":[],"outputs":[]},"transactions":[%s],"authorizations":[]}}}`,
		hash(1), mainHash(2), n.tx)
	return json.Unmarshal([]byte(answer), out)
}

// The template carries no txid, so the index encodes each transaction. The
// node wrote the txid of this one.
func TestThunderMempoolNamesTemplateTransactions(t *testing.T) {
	var golden struct {
		Tx             json.RawMessage `json:"tx"`
		CanonicalBytes string          `json:"canonical_bytes"`
		Txid           string          `json:"txid"`
	}
	raw, err := os.ReadFile("../chain/thunder/testdata/withdrawal_transaction.json")
	if err != nil {
		t.Fatalf("read transaction: %v", err)
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("decode transaction: %v", err)
	}

	txs, err := ThunderMempool{}.ReadMempool(context.Background(), chain.NewNode(templateNode{tx: golden.Tx}))
	if err != nil {
		t.Fatalf("read mempool: %v", err)
	}
	if len(txs) != 1 {
		t.Fatalf("read %d transactions, want 1", len(txs))
	}
	if txs[0].Txid.String() != golden.Txid {
		t.Errorf("txid = %s, want %s", txs[0].Txid, golden.Txid)
	}
	if txs[0].Raw.String() != golden.CanonicalBytes || txs[0].Size != uint64(len(golden.CanonicalBytes)/2) {
		t.Errorf("entry = %d bytes %s, want %s", txs[0].Size, txs[0].Raw, golden.CanonicalBytes)
	}
}
