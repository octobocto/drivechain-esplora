// Package mainchain reads BIP300 state from a bip300301 enforcer.
//
// The enforcer serves its ValidatorService as Connect over plain HTTP, so a
// JSON post reads it. That keeps this module free of a protobuf toolchain.
package mainchain

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// callTimeout bounds one enforcer call.
const callTimeout = 15 * time.Second

// Enforcer reads the BIP300 view of the mainchain.
type Enforcer struct {
	baseURL string
	http    *http.Client
}

// New reads through one enforcer, at its Connect address.
func New(baseURL string) *Enforcer {
	return &Enforcer{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: callTimeout},
	}
}

// URL is the enforcer this client reads.
func (e *Enforcer) URL() string { return e.baseURL }

// Sidechain is one slot of the hashrate escrow.
type Sidechain struct {
	// Slot is the sidechain number, 0 to 255.
	Slot uint32 `json:"slot"`
	// Title and Description come from the M1 proposal the slot activated with.
	Title       string `json:"title"`
	Description string `json:"description"`
	// VoteCount is how many blocks voted the proposal in.
	VoteCount        uint32 `json:"vote_count"`
	ProposalHeight   uint32 `json:"proposal_height"`
	ActivationHeight uint32 `json:"activation_height"`
	// BalanceSats is what the treasury holds, and CTIP names the output that
	// holds it. A deposit spends that output, so a wallet needs both.
	BalanceSats int64  `json:"balance_sats"`
	CtipTxid    string `json:"ctip_txid"`
	CtipVout    uint32 `json:"ctip_vout"`
}

// Sidechains lists every activated slot, in slot order.
func (e *Enforcer) Sidechains(ctx context.Context) ([]Sidechain, error) {
	var resp struct {
		Sidechains []struct {
			SidechainNumber uint32 `json:"sidechainNumber"`
			// The enforcer parses the M1 declaration for us. It reports none
			// for a slot whose declaration is not a version 0, and that slot
			// then carries no title.
			Declaration *struct {
				V0 *struct {
					Title       string `json:"title"`
					Description string `json:"description"`
				} `json:"v0"`
			} `json:"declaration"`
			VoteCount        uint32 `json:"voteCount"`
			ProposalHeight   uint32 `json:"proposalHeight"`
			ActivationHeight uint32 `json:"activationHeight"`
		} `json:"sidechains"`
	}
	if err := e.call(ctx, "GetSidechains", &resp); err != nil {
		return nil, err
	}

	out := make([]Sidechain, 0, len(resp.Sidechains))
	for _, s := range resp.Sidechains {
		chain := Sidechain{
			Slot:             s.SidechainNumber,
			VoteCount:        s.VoteCount,
			ProposalHeight:   s.ProposalHeight,
			ActivationHeight: s.ActivationHeight,
		}
		if s.Declaration != nil && s.Declaration.V0 != nil {
			chain.Title = s.Declaration.V0.Title
			chain.Description = s.Declaration.V0.Description
		}
		out = append(out, chain)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slot < out[j].Slot })
	return out, nil
}

// Ctip reads the treasury output of one slot: what it holds, and the outpoint
// that holds it. A deposit spends that outpoint, so a wallet needs both.
//
// A slot the enforcer knows no treasury for answers false.
func (e *Enforcer) Ctip(ctx context.Context, slot uint32) (Ctip, bool, error) {
	var resp struct {
		Ctip *struct {
			Txid struct {
				Hex string `json:"hex"`
			} `json:"txid"`
			// Connect JSON leaves out a zero, so vout is absent on the first
			// output, and an int64 arrives as a string.
			Vout  uint32 `json:"vout"`
			Value string `json:"value"`
		} `json:"ctip"`
	}
	if err := e.post(ctx, "GetCtip",
		fmt.Sprintf(`{"sidechainNumber":%d}`, slot), &resp); err != nil {
		return Ctip{}, false, err
	}
	if resp.Ctip == nil {
		return Ctip{}, false, nil
	}
	value, err := strconv.ParseInt(resp.Ctip.Value, 10, 64)
	if err != nil && resp.Ctip.Value != "" {
		return Ctip{}, false, fmt.Errorf("the treasury holds %q, which is not a number", resp.Ctip.Value)
	}
	return Ctip{Txid: resp.Ctip.Txid.Hex, Vout: resp.Ctip.Vout, ValueSats: value}, true, nil
}

// Ctip is the treasury output of one slot.
type Ctip struct {
	Txid      string `json:"txid"`
	Vout      uint32 `json:"vout"`
	ValueSats int64  `json:"value_sats"`
}

// call posts an empty request to one ValidatorService method and decodes the
// answer.
func (e *Enforcer) call(ctx context.Context, method string, out any) error {
	return e.post(ctx, method, "{}", out)
}

// post sends one ValidatorService request and decodes the answer.
func (e *Enforcer) post(ctx context.Context, method, body string, out any) error {
	url := e.baseURL + "/cusf.mainchain.v1.ValidatorService/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url,
		bytes.NewReader([]byte(body)))
	if err != nil {
		return fmt.Errorf("build the %s request: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.http.Do(req)
	if err != nil {
		return fmt.Errorf("call %s: %w", method, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read the %s answer: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d: %s", method, resp.StatusCode,
			strings.TrimSpace(string(answer)))
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return fmt.Errorf("decode the %s answer: %w", method, err)
	}
	return nil
}

// BlockHeight reads the height of one mainchain block. A sidechain header
// names the mainchain block it merge mined against, and that hash alone tells
// a reader nothing.
//
// A hash the enforcer does not hold answers false.
func (e *Enforcer) BlockHeight(ctx context.Context, hash string) (uint32, bool, error) {
	var resp struct {
		HeaderInfos []struct {
			Height uint32 `json:"height"`
		} `json:"headerInfos"`
	}
	body := fmt.Sprintf(`{"blockHash":{"hex":%q}}`, hash)
	if err := e.post(ctx, "GetBlockHeaderInfo", body, &resp); err != nil {
		return 0, false, err
	}
	if len(resp.HeaderInfos) == 0 {
		return 0, false, nil
	}
	return resp.HeaderInfos[0].Height, true, nil
}

// PegBlock is one mainchain block that holds sidechain events.
type PegBlock struct {
	// Hash is the block hash, in display order.
	Hash   string
	Height uint32
	Events []PegEvent
}

// PegEvent is one deposit or one withdrawal bundle event. Exactly one field is
// set.
type PegEvent struct {
	Deposit *Deposit
	Bundle  *BundleEvent
}

// Deposit is one payment into the sidechain escrow.
type Deposit struct {
	// Txid is the mainchain txid, in display order.
	Txid string
	Vout uint32
	// Address is the sidechain address bytes the depositor wrote.
	Address   []byte
	ValueSats uint64
}

// BundleStatus is what the mainchain did with a withdrawal bundle.
type BundleStatus string

const (
	BundleSubmitted BundleStatus = "submitted"
	BundleSucceeded BundleStatus = "succeeded"
	BundleFailed    BundleStatus = "failed"
)

// BundleEvent is one change of a withdrawal bundle on the mainchain.
type BundleEvent struct {
	// M6id is the bundle txid in byte order, not in display order.
	M6id   [32]byte
	Status BundleStatus
}

type hexField struct {
	Hex *string `json:"hex"`
}

type pegDepositWire struct {
	Outpoint *struct {
		Txid hexField `json:"txid"`
		Vout *uint32  `json:"vout"`
	} `json:"outpoint"`
	Output *struct {
		Address   *hexField `json:"address"`
		ValueSats *string   `json:"valueSats"`
	} `json:"output"`
}

type pegBundleWire struct {
	M6id  hexField `json:"m6id"`
	Event *struct {
		Submitted *json.RawMessage `json:"submitted"`
		Succeeded *json.RawMessage `json:"succeeded"`
		Failed    *json.RawMessage `json:"failed"`
	} `json:"event"`
}

// TwoWayPegData lists the blocks with events for one slot, oldest first. It
// covers the blocks after start, up to and including end. A nil start reaches
// back to the mainchain genesis.
func (e *Enforcer) TwoWayPegData(ctx context.Context, slot uint32, start *string, end string) ([]PegBlock, error) {
	request := map[string]any{
		"sidechainId":  slot,
		"endBlockHash": map[string]string{"hex": end},
	}
	if start != nil {
		// The enforcer answers a start equal to end with that block, not with
		// an empty range.
		if *start == end {
			return nil, nil
		}
		request["startBlockHash"] = map[string]string{"hex": *start}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encode the GetTwoWayPegData request: %w", err)
	}
	var resp struct {
		Blocks []struct {
			HeaderInfo struct {
				BlockHash hexField `json:"blockHash"`
				Height    uint32   `json:"height"`
			} `json:"blockHeaderInfo"`
			Info struct {
				Events []struct {
					Deposit          *pegDepositWire `json:"deposit"`
					WithdrawalBundle *pegBundleWire  `json:"withdrawalBundle"`
				} `json:"events"`
			} `json:"blockInfo"`
		} `json:"blocks"`
	}
	if err := e.post(ctx, "GetTwoWayPegData", string(body), &resp); err != nil {
		return nil, err
	}

	var out []PegBlock
	for _, block := range resp.Blocks {
		if len(block.Info.Events) == 0 {
			continue
		}
		if block.HeaderInfo.BlockHash.Hex == nil {
			return nil, fmt.Errorf("a GetTwoWayPegData block has no hash")
		}
		peg := PegBlock{Hash: *block.HeaderInfo.BlockHash.Hex, Height: block.HeaderInfo.Height}
		for i, event := range block.Info.Events {
			var parsed PegEvent
			switch {
			case event.Deposit != nil:
				deposit, err := event.Deposit.parse()
				if err != nil {
					return nil, fmt.Errorf("block %s event %d: %w", peg.Hash, i, err)
				}
				parsed.Deposit = &deposit
			case event.WithdrawalBundle != nil:
				bundle, err := event.WithdrawalBundle.parse()
				if err != nil {
					return nil, fmt.Errorf("block %s event %d: %w", peg.Hash, i, err)
				}
				parsed.Bundle = &bundle
			default:
				return nil, fmt.Errorf("block %s event %d names no known kind", peg.Hash, i)
			}
			peg.Events = append(peg.Events, parsed)
		}
		out = append(out, peg)
	}
	return out, nil
}

func (w *pegDepositWire) parse() (Deposit, error) {
	if w.Outpoint == nil || w.Outpoint.Txid.Hex == nil || w.Outpoint.Vout == nil {
		return Deposit{}, fmt.Errorf("deposit has no full outpoint")
	}
	if w.Output == nil || w.Output.Address == nil || w.Output.Address.Hex == nil ||
		w.Output.ValueSats == nil {
		return Deposit{}, fmt.Errorf("deposit has no full output")
	}
	address, err := hex.DecodeString(*w.Output.Address.Hex)
	if err != nil {
		return Deposit{}, fmt.Errorf("decode deposit address: %w", err)
	}
	value, err := strconv.ParseUint(*w.Output.ValueSats, 10, 64)
	if err != nil {
		return Deposit{}, fmt.Errorf("deposit value %q is not a number: %w", *w.Output.ValueSats, err)
	}
	return Deposit{
		Txid:      *w.Outpoint.Txid.Hex,
		Vout:      *w.Outpoint.Vout,
		Address:   address,
		ValueSats: value,
	}, nil
}

func (w *pegBundleWire) parse() (BundleEvent, error) {
	if w.M6id.Hex == nil {
		return BundleEvent{}, fmt.Errorf("bundle event has no m6id")
	}
	raw, err := hex.DecodeString(*w.M6id.Hex)
	if err != nil {
		return BundleEvent{}, fmt.Errorf("decode bundle m6id: %w", err)
	}
	if len(raw) != 32 {
		return BundleEvent{}, fmt.Errorf("bundle m6id %s is %d bytes, want 32", *w.M6id.Hex, len(raw))
	}
	out := BundleEvent{}
	copy(out.M6id[:], raw)
	switch {
	case w.Event == nil:
		return BundleEvent{}, fmt.Errorf("bundle event %s has no status", *w.M6id.Hex)
	case w.Event.Submitted != nil:
		out.Status = BundleSubmitted
	case w.Event.Succeeded != nil:
		out.Status = BundleSucceeded
	case w.Event.Failed != nil:
		out.Status = BundleFailed
	default:
		return BundleEvent{}, fmt.Errorf("bundle event %s names no known status", *w.M6id.Hex)
	}
	return out, nil
}
