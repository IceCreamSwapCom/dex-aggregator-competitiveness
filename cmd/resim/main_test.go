package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/api"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/config"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/sim"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/slots"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/upstream"
)

// node is a fake chain: the taker holds 10 of tokenOut before the swap, every
// swap leaves it with 1010 at block 0x10 and reverts at 0x20, and is estimated
// at 138,464 gas. Every block's timestamp is 0x1000. It records the block
// overrides of the swaps.
type node struct {
	mu    sync.Mutex
	next  []string // number@time, "@" for none
	quote int      // swaps run with the state override of quoteStore
}

// quoteStore is a pAMM quote store Titan streamed a slot of.
const quoteStore = "0xda7afeed021eafc1c1af9c362de477dad0396b81"

func (n *node) serve(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64            `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "eth_estimateGas" {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x21ce0"})
			return
		}
		if req.Method == "eth_getBlockByNumber" {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]string{"timestamp": "0x1000"}})
			return
		}
		var call map[string]string
		var block string
		_ = json.Unmarshal(req.Params[0], &call)
		_ = json.Unmarshal(req.Params[1], &block)
		word := func(v int64) []byte { return big.NewInt(v).FillBytes(make([]byte, 32)) }
		var result []byte
		switch {
		case strings.HasPrefix(call["data"], "0x70a08231"): // balanceOf
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x" + hex.EncodeToString(word(10))})
			return
		case block == "0x10":
			result = slices.Concat(word(1), word(1010), word(120_000), word(128), word(0))
		default:
			result = slices.Concat(word(0), word(0), word(120_000), word(128), word(0))
		}
		var next map[string]string
		if len(req.Params) > 3 {
			_ = json.Unmarshal(req.Params[3], &next)
		}
		var state map[string]json.RawMessage
		_ = json.Unmarshal(req.Params[2], &state)
		n.mu.Lock()
		if _, ok := state[quoteStore]; ok {
			n.quote++
		}
		n.next = append(n.next, next["number"]+"@"+next["time"])
		n.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x" + hex.EncodeToString(result)})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestResimulate(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"methodologyVersion":"test","roundsPerMinute":1,"quoteTimeout":"5s","staleDelay":"30s",
		"gasLimitMultiplier":1.5,"slippageBps":{"default":50,"stable":10},"aggregators":["x"],
		"chains":[{"id":8453,"name":"Base","maxTxGas":16777216,"blockTime":"2s","weight":1,
		"tokens":{"ETH":{"address":"0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE","decimals":18,"sizes":{"1k":"0.3"}},
		          "USDC":{"address":"0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913","decimals":6,"sizes":{"1k":"1000"}}},
		"pairs":[{"a":"ETH","b":"USDC","sizes":{"1k":1}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	slotsAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"balance_slot_overwrite":"1","approval_slot_overwrite":"2"}`))
	}))
	t.Cleanup(slotsAPI.Close)
	sl := slots.New(upstream.New(slotsAPI.Client(), slotsAPI.URL, nil))
	chain := &node{}
	rpcURL := chain.serve(t)

	// What the collector stored for the same chain: 1000 out, 120,000 measured gas
	// − 2,600 + 21,000 + 64 calldata gas = 138,464, a limit of 1.5 × the estimate.
	stored := func() *api.Round {
		return &api.Round{
			ID: "r1", ChainID: 8453, TokenIn: "0x833589fcd6edb6e08f4c7c32d4f71b54bda02913", TokenOut: "0xfde4c96c8593536e31f229ea8f37b2ada2699bb2",
			AmountIn: "1000000", Taker: "0x00000000000000000000000000000000000a0001", T0Block: 0x10, T0GasPrice: "7", T30Block: 0x20,
			T30GasPrice: "8", MethodologyVersion: "0.4",
			Quotes: []api.Quote{
				{Aggregator: "a", Status: "ok", TxTo: "0x6131b5fae19ea4f9d964eac0408e4408b66337b5", TxData: "0x12345678", TxValue: "0",
					Spender: "0x6131b5fae19ea4f9d964eac0408e4408b66337b5", GasLimit: 207_696,
					T0:  &api.Simulation{Success: true, AmountOut: "1000", Gas: 138_464},
					T30: &api.Simulation{Success: false, AmountOut: "0", Gas: 138_464, Revert: "reverted without data"}},
				{Aggregator: "b", Status: "no_route"},
			},
		}
	}

	var out bytes.Buffer
	diffs, err := resimulate(context.Background(), &out, cfg, stored(), sl, func(uint64) string { return rpcURL })
	if err != nil || diffs != 0 {
		t.Fatalf("diffs %d, %v\n%s", diffs, err, out.String())
	}
	if strings.Count(out.String(), " same ") != 2 {
		t.Errorf("output:\n%s", out.String())
	}
	// The run at T0 and the run at T30: each in the block after its own, 2 s later.
	if want := []string{"0x11@0x1002", "0x21@0x1002"}; !slices.Equal(chain.next, want) {
		t.Errorf("block overrides %v, want %v", chain.next, want)
	}

	// Rounds of methodology 0.1, 0.2 and from 0.5 on ran at the end of their pinned
	// blocks, and are re-simulated there.
	for _, v := range []string{"0.2", "0.5"} {
		chain.next = nil
		rd := stored()
		rd.MethodologyVersion = v
		if diffs, err := resimulate(context.Background(), &out, cfg, rd, sl, func(uint64) string { return rpcURL }); err != nil || diffs != 0 {
			t.Fatalf("%s: diffs %d, %v", v, diffs, err)
		}
		if want := []string{"@", "@"}; !slices.Equal(chain.next, want) {
			t.Errorf("%s: block overrides %v", v, chain.next)
		}
	}

	// From 0.6 a round on a chain with a Titan feed stores the next block its
	// swaps ran in, with the pAMM state, and is re-simulated there.
	chain.next, chain.quote = nil, 0
	rd := stored()
	rd.MethodologyVersion = "0.6"
	quote := sim.State{quoteStore: {StateDiff: map[string]string{"0x01": "0x02"}}}
	rd.T0Next, rd.T30Next = &sim.Next{Time: 0x100c, State: quote}, &sim.Next{Time: 0x1018, State: quote}
	if diffs, err := resimulate(context.Background(), &out, cfg, rd, sl, func(uint64) string { return rpcURL }); err != nil || diffs != 0 {
		t.Fatalf("0.6: diffs %d, %v", diffs, err)
	}
	if want := []string{"0x11@0x100c", "0x21@0x1018"}; !slices.Equal(chain.next, want) || chain.quote != 2 {
		t.Errorf("0.6: block overrides %v, %d with the pAMM state", chain.next, chain.quote)
	}

	rd = stored()
	rd.Quotes[0].T0.AmountOut = "1001" // the collector stored something else
	out.Reset()
	if diffs, err := resimulate(context.Background(), &out, cfg, rd, sl, func(uint64) string { return rpcURL }); err != nil || diffs != 1 {
		t.Fatalf("diffs %d, %v\n%s", diffs, err, out.String())
	}
	if !strings.Contains(out.String(), "DIFF  stored ok out 1001") || !strings.Contains(out.String(), "now    ok out 1000") {
		t.Errorf("output:\n%s", out.String())
	}

	rd = stored()
	rd.ChainID = 1
	if _, err := resimulate(context.Background(), &out, cfg, rd, sl, func(uint64) string { return rpcURL }); err == nil {
		t.Error("a chain outside the config was re-simulated")
	}
}
