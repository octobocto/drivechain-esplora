package mainchain

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

type pegFixture struct {
	Start    string          `json:"start"`
	End      string          `json:"end"`
	Response json.RawMessage `json:"response"`
}

// pegServer answers GetTwoWayPegData with one fixed body, and records each
// request it reads.
func pegServer(t *testing.T, answer []byte) (*Enforcer, *[]map[string]any) {
	t.Helper()
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cusf.mainchain.v1.ValidatorService/GetTwoWayPegData" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requests = append(requests, request)
		_, _ = w.Write(answer)
	}))
	t.Cleanup(server.Close)
	return New(server.URL), &requests
}

func readPegFixture(t *testing.T, name string) pegFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var fixture pegFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return fixture
}

// The signet enforcer answered the range after block 806 up to block 808 with
// blocks 807 and 808, so the start is exclusive and the end is inclusive.
// Block 808 holds no thunder event, so it leaves the list.
func TestTwoWayPegDataReadsARealDeposit(t *testing.T) {
	fixture := readPegFixture(t, "two_way_peg_data_806_808.json")
	enforcer, requests := pegServer(t, fixture.Response)

	blocks, err := enforcer.TwoWayPegData(context.Background(), 9, &fixture.Start, fixture.End)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if len(*requests) != 1 {
		t.Fatalf("sent %d requests, want 1", len(*requests))
	}
	request := (*requests)[0]
	if request["sidechainId"] != float64(9) {
		t.Errorf("sidechainId = %v, want 9", request["sidechainId"])
	}
	if got := request["startBlockHash"].(map[string]any)["hex"]; got != fixture.Start {
		t.Errorf("start = %v, want %s", got, fixture.Start)
	}
	if got := request["endBlockHash"].(map[string]any)["hex"]; got != fixture.End {
		t.Errorf("end = %v, want %s", got, fixture.End)
	}

	if len(blocks) != 1 || blocks[0].Height != 807 || len(blocks[0].Events) != 1 {
		t.Fatalf("blocks = %+v, want block 807 with one event", blocks)
	}
	deposit := blocks[0].Events[0].Deposit
	if deposit == nil {
		t.Fatal("the event is not a deposit")
	}
	want := Deposit{
		Txid:      "c98fe14e8a5f6b7bcf5b75e19985653c89d955bcd6a3fa2d8b169d0f32aef058",
		Vout:      0,
		Address:   []byte("2WAiGF8cCqHpN6teu3H3XFGyuXJP"),
		ValueSats: 100000000,
	}
	if deposit.Txid != want.Txid || deposit.Vout != want.Vout ||
		string(deposit.Address) != string(want.Address) || deposit.ValueSats != want.ValueSats {
		t.Errorf("deposit = %+v, want %+v", *deposit, want)
	}
}

// The enforcer answers a start equal to the end with that block. The node
// reads an empty range there, so no request goes out.
func TestTwoWayPegDataReadsNothingForAnEmptyRange(t *testing.T) {
	enforcer, requests := pegServer(t, []byte(`{"blocks":[]}`))
	hash := "00000022ea606bad81553d62c9fc0023fb180c6506e2f4c7e576c2afc509031e"

	blocks, err := enforcer.TwoWayPegData(context.Background(), 9, &hash, hash)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(blocks) != 0 || len(*requests) != 0 {
		t.Errorf("read %d blocks with %d requests, want none", len(blocks), len(*requests))
	}
}

func TestTwoWayPegDataWithNoStartReadsFromGenesis(t *testing.T) {
	enforcer, requests := pegServer(t, []byte(`{"blocks":[]}`))

	if _, err := enforcer.TwoWayPegData(context.Background(), 9, nil, "00ff"); err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*requests) != 1 {
		t.Fatalf("sent %d requests, want 1", len(*requests))
	}
	if _, ok := (*requests)[0]["startBlockHash"]; ok {
		t.Error("the request names a start block, want none")
	}
}

func TestTwoWayPegDataReadsBundleEvents(t *testing.T) {
	answer := []byte(`{"blocks":[{"blockHeaderInfo":{"blockHash":{"hex":"aa"},"height":5},"blockInfo":{"events":[
		{"withdrawalBundle":{"m6id":{"hex":"0102030405060708091011121314151617181920212223242526272829303132"},"event":{"submitted":{}}}},
		{"withdrawalBundle":{"m6id":{"hex":"0102030405060708091011121314151617181920212223242526272829303132"},"event":{"succeeded":{"sequenceNumber":"1"}}}},
		{"withdrawalBundle":{"m6id":{"hex":"0102030405060708091011121314151617181920212223242526272829303132"},"event":{"failed":{}}}}
	]}}]}`)
	enforcer, _ := pegServer(t, answer)

	blocks, err := enforcer.TwoWayPegData(context.Background(), 9, nil, "aa")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(blocks) != 1 || len(blocks[0].Events) != 3 {
		t.Fatalf("blocks = %+v, want one block with three events", blocks)
	}
	for i, want := range []BundleStatus{BundleSubmitted, BundleSucceeded, BundleFailed} {
		bundle := blocks[0].Events[i].Bundle
		if bundle == nil || bundle.Status != want {
			t.Fatalf("event %d = %+v, want status %s", i, bundle, want)
		}
		// The enforcer writes an m6id in byte order, not in display order.
		if bundle.M6id[0] != 0x01 || bundle.M6id[31] != 0x32 {
			t.Errorf("event %d m6id = %x, want the bytes as sent", i, bundle.M6id)
		}
	}
}

func TestTwoWayPegDataRejectsADepositWithNoValue(t *testing.T) {
	answer := []byte(`{"blocks":[{"blockHeaderInfo":{"blockHash":{"hex":"aa"},"height":5},"blockInfo":{"events":[
		{"deposit":{"outpoint":{"txid":{"hex":"bb"},"vout":0},"output":{"address":{"hex":"00"}}}}
	]}}]}`)
	enforcer, _ := pegServer(t, answer)

	if _, err := enforcer.TwoWayPegData(context.Background(), 9, nil, "aa"); err == nil {
		t.Fatal("read succeeded, want an error for a deposit with no value")
	}
}

// Signet block 926 holds a deposit to a mainchain address. The enforcer passes
// the bytes on as written, and the sidechain decides what they mean.
func TestTwoWayPegDataKeepsTheDepositAddressBytes(t *testing.T) {
	fixture := readPegFixture(t, "two_way_peg_data_925_926.json")
	enforcer, _ := pegServer(t, fixture.Response)

	blocks, err := enforcer.TwoWayPegData(context.Background(), 9, &fixture.Start, fixture.End)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(blocks) != 1 || blocks[0].Height != 926 || len(blocks[0].Events) != 1 {
		t.Fatalf("blocks = %+v, want block 926 with one event", blocks)
	}
	deposit := blocks[0].Events[0].Deposit
	if deposit == nil || string(deposit.Address) != "bc1q75v4um0k9xyadyj4pt02esq5ghefj8za9qsz8j" {
		t.Errorf("deposit = %+v, want the mainchain address bytes", deposit)
	}
}
