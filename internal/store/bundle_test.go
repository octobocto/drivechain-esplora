package store_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/octobocto/drivechain-esplora/internal/chain"
	"github.com/octobocto/drivechain-esplora/internal/store"
)

func withdrawalOutput(o chain.OutPoint, a chain.Address, sats int64) store.Output {
	out := output(o, a, sats)
	out.Content = json.RawMessage(`{"Withdrawal":{"value":1000,"main_fee":250,"main_address":"tb1qexample"}}`)
	out.ContentType = "withdrawal"
	return out
}

// A bundle built at one height leaves the unspent withdrawals, and a failed
// bundle that creates its outputs again reads as returned.
func TestBundleRowsReadBack(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	m6id := hash(0x66)

	first := block(0, hash(0xa0), nil)
	first.Creates = []store.Output{
		withdrawalOutput(regular(hash(0x01), 0), addr(1), 1250),
		withdrawalOutput(regular(hash(0x01), 1), addr(2), 1250),
		output(regular(hash(0x01), 2), addr(3), 500),
	}
	if _, err := st.Apply(ctx, first); err != nil {
		t.Fatalf("apply block 0: %v", err)
	}

	held, err := st.UnspentWithdrawals(ctx)
	if err != nil {
		t.Fatalf("unspent withdrawals: %v", err)
	}
	if len(held) != 2 {
		t.Fatalf("holds %d withdrawals, want 2", len(held))
	}
	for _, w := range held {
		if w.OutPoint.Source != hash(0x01) || (w.Address != addr(1) && w.Address != addr(2)) {
			t.Errorf("withdrawal = %+v, want one of the two block 0 withdrawals", w)
		}
	}

	prev := first.Hash
	second := block(1, hash(0xa1), &prev)
	second.Spends = []store.Spend{{
		OutPoint: regular(hash(0x01), 0), Source: m6id, Kind: chain.SpendWithdrawal,
	}}
	if _, err := st.Apply(ctx, second); err != nil {
		t.Fatalf("apply block 1: %v", err)
	}

	held, err = st.UnspentWithdrawals(ctx)
	if err != nil {
		t.Fatalf("unspent withdrawals: %v", err)
	}
	if len(held) != 1 || held[0].OutPoint != regular(hash(0x01), 1) {
		t.Errorf("withdrawals = %+v, want only output 1", held)
	}
	for height, want := range map[uint32]int{0: 0, 1: 1, 2: 0} {
		built, err := st.BundlesBuiltAt(ctx, height)
		if err != nil {
			t.Fatalf("bundles built at %d: %v", height, err)
		}
		if len(built) != want || (want == 1 && built[0] != m6id) {
			t.Errorf("bundles built at %d = %v, want %d", height, built, want)
		}
	}

	returned, err := st.BundleReturned(ctx, m6id)
	if err != nil || returned {
		t.Fatalf("returned = %t, %v; want false", returned, err)
	}
	prev = second.Hash
	third := block(2, hash(0xa2), &prev)
	third.Creates = []store.Output{withdrawalOutput(chain.OutPoint{
		Kind: chain.KindUnsuccessfulWithdrawal, Source: m6id, Height: 2,
	}, addr(1), 1250)}
	if _, err := st.Apply(ctx, third); err != nil {
		t.Fatalf("apply block 2: %v", err)
	}
	returned, err = st.BundleReturned(ctx, m6id)
	if err != nil || !returned {
		t.Fatalf("returned = %t, %v; want true", returned, err)
	}
}
