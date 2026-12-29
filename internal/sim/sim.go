// Package sim simulates an aggregator's transaction the way the taker's wallet
// would send it, with eth_call at a given block, and measures what the taker
// receives. METHODOLOGY.md explains every rule in here; the code is meant to be
// read next to it.
package sim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/config"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/rpc"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/slots"
)

// The gas price is baseFee + the median tip of the last tipBlocks blocks, each
// block's tip being its median (50th percentile) priority fee.
const tipBlocks = 20

// Gas the proxy's own work needs on top of the swap's gas limit: its calldata
// head, the balance read before and after the swap, and with value the 9,000
// a value-carrying CALL costs. The swap then sees about the gasleft() it would
// see in a transaction with the same gas limit.
const (
	proxyGas      = 15_000
	proxyValueGas = 9_000
)

// Simulator simulates on one chain.
type Simulator struct {
	rpc                *rpc.Client
	chainID            uint64
	maxTxGas           uint64
	gasLimitMultiplier float64
	blockTime          time.Duration // how often NextTime asks for the next block
	nextBlockSeconds   uint64        // for resim: the next block's timestamp is this much after its parent's
}

func New(c *rpc.Client, ch config.Chain, gasLimitMultiplier float64) *Simulator {
	return &Simulator{rpc: c, chainID: ch.ID, maxTxGas: ch.MaxTxGas, gasLimitMultiplier: gasLimitMultiplier,
		blockTime: ch.BlockTime.Duration, nextBlockSeconds: nextBlockSeconds(ch.BlockTime.Duration)}
}

// nextBlockSeconds is the chain's block time in whole seconds, rounded up:
// block timestamps count seconds, and the next block is never earlier.
func nextBlockSeconds(blockTime time.Duration) uint64 {
	return max(1, uint64(math.Ceil(blockTime.Seconds())))
}

// Block is a pinned block and the gas price transactions are simulated with there.
//
// With Next set, as the collector sets it, a swap is simulated as the first
// transaction of the next block: on the state after block Number, with
// block.number Number+1, Next's timestamp and Next's state overrides. Without
// it, as resim runs rounds of methodology 0.1, 0.2 and 0.5, it is simulated at
// the end of block Number, as a plain eth_call at that block runs.
type Block struct {
	Number   uint64
	BaseFee  *big.Int // 0 on a chain without EIP-1559
	GasPrice *big.Int
	Next     *Next
}

// Next is the block after a pinned one, as a swap is simulated in it: the
// timestamp the block really has, and on a chain with a Titan feed
// (config.Chain.Titan), when the block carries the pAMM makers' quotes, the
// state of the pAMM venues it was built with, which is what their makers wrote
// in front of its trades (package pamm).
type Next struct {
	Time  uint64 `json:"time"`            // block.timestamp
	State State  `json:"state,omitempty"` // the pAMM venues' state; none in a block without the makers' quotes
}

// State is a state override set as eth_call takes it, by lower-case address.
type State map[string]Account

// Account is one account's state override. StateDiff sets single storage
// slots; State replaces the whole storage.
type Account struct {
	Balance   string            `json:"balance,omitempty"`
	Nonce     string            `json:"nonce,omitempty"`
	Code      string            `json:"code,omitempty"`
	State     map[string]string `json:"state,omitempty"`
	StateDiff map[string]string `json:"stateDiff,omitempty"`
}

// with is s and on top of it add, without changing either: add's values win.
// A slot add sets on an account whose storage s replaces goes into that
// replacement.
func (s State) with(add State) State {
	out := maps.Clone(s)
	if out == nil {
		out = State{}
	}
	for addr, a := range add {
		o := out[addr]
		o.Balance, o.Nonce, o.Code = cmp.Or(a.Balance, o.Balance), cmp.Or(a.Nonce, o.Nonce), cmp.Or(a.Code, o.Code)
		switch {
		case a.State != nil:
			o.State, o.StateDiff = a.State, nil
		case o.State != nil:
			o.State = maps.Clone(o.State)
			maps.Copy(o.State, a.StateDiff)
		case a.StateDiff != nil:
			o.StateDiff = maps.Clone(o.StateDiff)
			if o.StateDiff == nil {
				o.StateDiff = map[string]string{}
			}
			maps.Copy(o.StateDiff, a.StateDiff)
		}
		out[addr] = o
	}
	return out
}

// NextAfter is block n's next block as resim simulates rounds of methodology
// 0.3 and 0.4 in it, which did not store it: block n's timestamp plus the
// chain's block time.
func (s *Simulator) NextAfter(ctx context.Context, n uint64) (*Next, error) {
	t, ok, err := s.Timestamp(ctx, n)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("the node does not have block %d", n)
	}
	return &Next{Time: t + s.nextBlockSeconds}, nil
}

// Pin reads the latest block and the gas price a transaction pays in it, with
// one call: eth_feeHistory up to "latest" also names that block and its base
// fee. On a chain without EIP-1559 the base fee is 0 and the tips are the
// whole gas prices transactions paid.
func (s *Simulator) Pin(ctx context.Context) (Block, error) {
	var history struct {
		OldestBlock  string     `json:"oldestBlock"`
		BaseFees     []string   `json:"baseFeePerGas"` // one per block, and one more for the next block
		GasUsedRatio []float64  `json:"gasUsedRatio"`  // one per block
		Reward       [][]string `json:"reward"`
	}
	err := s.rpc.Call(ctx, &history, "eth_feeHistory", hexBig(big.NewInt(tipBlocks)), "latest", []int{50})
	if err != nil {
		return Block{}, err
	}
	blocks := len(history.GasUsedRatio)
	oldest, ok := parseHexBig(history.OldestBlock)
	if !ok || !oldest.IsUint64() || blocks == 0 {
		return Block{}, fmt.Errorf("eth_feeHistory names no blocks (oldestBlock %q)", history.OldestBlock)
	}
	b := Block{Number: oldest.Uint64() + uint64(blocks) - 1, BaseFee: new(big.Int)}
	if len(history.BaseFees) >= blocks {
		if b.BaseFee, ok = parseHexBig(history.BaseFees[blocks-1]); !ok {
			return Block{}, fmt.Errorf("block %d has base fee %q", b.Number, history.BaseFees[blocks-1])
		}
	}
	var tips []*big.Int
	for _, r := range history.Reward {
		if len(r) == 1 {
			if tip, ok := parseHexBig(r[0]); ok {
				tips = append(tips, tip)
			}
		}
	}
	if len(tips) == 0 {
		return Block{}, errors.New("eth_feeHistory returned no rewards")
	}
	slices.SortFunc(tips, func(x, y *big.Int) int { return x.Cmp(y) })
	b.GasPrice = new(big.Int).Add(b.BaseFee, tips[len(tips)/2])
	return b, nil
}

// Timestamp is block n's timestamp. ok is false while the node does not have
// the block.
func (s *Simulator) Timestamp(ctx context.Context, n uint64) (t uint64, ok bool, err error) {
	var header *struct {
		Timestamp string `json:"timestamp"`
	}
	if err := s.rpc.Call(ctx, &header, "eth_getBlockByNumber", hexBig(new(big.Int).SetUint64(n)), false); err != nil {
		return 0, false, fmt.Errorf("block %d: %w", n, err)
	}
	if header == nil {
		return 0, false, nil
	}
	v, ok := parseHexBig(header.Timestamp)
	if !ok || !v.IsUint64() || v.Sign() == 0 {
		return 0, false, fmt.Errorf("block %d has timestamp %q", n, header.Timestamp)
	}
	return v.Uint64(), true, nil
}

// Senders are the senders of block n's transactions, in lower case, in the
// block's order. The node has to have the block.
func (s *Simulator) Senders(ctx context.Context, n uint64) ([]string, error) {
	var block *struct {
		Transactions []struct {
			From string `json:"from"`
		} `json:"transactions"`
	}
	if err := s.rpc.Call(ctx, &block, "eth_getBlockByNumber", hexBig(new(big.Int).SetUint64(n)), true); err != nil {
		return nil, fmt.Errorf("block %d: %w", n, err)
	}
	if block == nil {
		return nil, fmt.Errorf("the node does not have block %d", n)
	}
	senders := make([]string, len(block.Transactions))
	for i, tx := range block.Transactions {
		senders[i] = strings.ToLower(tx.From)
	}
	return senders, nil
}

// NextTime is the timestamp of block n+1, the block a transaction sent while
// block n is the latest lands in. It waits until the node has that block,
// asking once per block time.
func (s *Simulator) NextTime(ctx context.Context, n uint64) (uint64, error) {
	for {
		t, ok, err := s.Timestamp(ctx, n+1)
		if err != nil || ok {
			return t, err
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("waiting for block %d: %w", n+1, ctx.Err())
		case <-time.After(s.blockTime):
		}
	}
}

// call runs eth_call in block b with the state overrides: at the end of block
// b, or in the next block, on top of its state, when b.Next is set.
func (s *Simulator) call(ctx context.Context, out any, call map[string]any, b Block, overrides State) error {
	number := hexBig(new(big.Int).SetUint64(b.Number))
	if b.Next == nil {
		return s.rpc.Call(ctx, out, "eth_call", call, number, overrides)
	}
	return s.rpc.Call(ctx, out, "eth_call", call, number, b.Next.State.with(overrides), map[string]string{
		"number": hexBig(new(big.Int).SetUint64(b.Number + 1)),
		"time":   hexBig(new(big.Int).SetUint64(b.Next.Time)),
	})
}

// Swap is an aggregator's transaction and what the taker sells with it.
type Swap struct {
	Taker    string
	TokenIn  string // config.NativeToken for the native coin
	TokenOut string
	AmountIn *big.Int
	Slots    slots.Keys // where tokenIn keeps the taker's balance and allowance; ERC-20 only
	To       string
	Data     []byte
	Value    *big.Int
	// OutBefore is the taker's tokenOut balance before the swap, for an ERC-20
	// tokenOut, from Balance; nil counts as 0.
	OutBefore *big.Int
}

// Balance is holder's balance of an ERC-20 token at block b. The proxy reports
// an ERC-20 output as the balance after the swap; the balance before comes from
// this separate call, so that the swap finds the token as cold as in a real
// transaction (see contracts/SimulationProxy.sol). A round reads it once: all
// its swaps start from the same fresh taker, which nothing else touches.
func (s *Simulator) Balance(ctx context.Context, b Block, token, holder string) (*big.Int, error) {
	call := map[string]any{"to": token, "data": fmt.Sprintf("0x%x", slices.Concat(balanceOfSelector, addressWord(holder)))}
	var out string
	if err := s.rpc.Call(ctx, &out, "eth_call", call, hexBig(new(big.Int).SetUint64(b.Number))); err != nil {
		return nil, fmt.Errorf("balance of %s: %w", token, err)
	}
	ret, err := hexBytes(out)
	if err != nil {
		return nil, fmt.Errorf("balance of %s: %w", token, err)
	}
	w, err := words(ret, 1)
	if err != nil {
		return nil, fmt.Errorf("balance of %s: %w", token, err)
	}
	return w[0], nil
}

// Result is what one simulation measured.
type Result struct {
	Success   bool
	AmountOut *big.Int // what the taker's balance of tokenOut grew by
	Gas       uint64   // what the swap uses as a transaction of its own
	Revert    string   // why it failed
}

// Run simulates the swap at block b as a transaction with the given gas limit.
// A swap that fails is a Result; an error means the simulation itself could
// not be run (the node, the network), which is never the aggregator's fault.
func (s *Simulator) Run(ctx context.Context, b Block, sw Swap, gasLimit uint64) (Result, error) {
	callGas := gasLimit + gasLimit/63 + proxyGas // a CALL forwards at most 63/64 of the gas left
	if sw.Value.Sign() > 0 {
		callGas += proxyValueGas
	}
	callGas = min(callGas, s.maxTxGas)

	data := slices.Concat(simulateSelector, addressWord(sw.To), addressWord(sw.TokenOut), word(big.NewInt(96)), bytesTail(sw.Data))
	taker := strings.ToLower(sw.Taker)
	overrides := takerState(b, sw, callGas)
	proxy := overrides[taker]
	proxy.Code = proxyCode
	overrides[taker] = proxy
	call := map[string]any{
		"from":     taker,
		"to":       taker,
		"gas":      hexBig(new(big.Int).SetUint64(callGas)),
		"gasPrice": hexBig(b.GasPrice),
		"value":    hexBig(sw.Value),
		"data":     fmt.Sprintf("0x%x", data),
	}

	var out string
	if err := s.call(ctx, &out, call, b, overrides); err != nil {
		if msg, ok := executionFailed(err); ok {
			return Result{Revert: msg}, nil
		}
		return Result{}, err
	}
	ret, err := hexBytes(out)
	if err != nil {
		return Result{}, fmt.Errorf("eth_call returned %.80q", out)
	}
	w, err := words(ret, 3)
	if err != nil {
		return Result{}, errors.New("the proxy returned nothing: the node ignored the state override")
	}
	returnData, err := dynamicBytes(ret, 3)
	if err != nil {
		return Result{}, fmt.Errorf("proxy return data: %w", err)
	}
	r := Result{Success: w[0].Sign() != 0, AmountOut: w[1], Gas: txGas(w[2].Uint64(), sw.Data, sw.Value)}
	if !r.Success {
		r.Revert = decodeRevert(returnData)
		return r, nil
	}
	if isNative(sw.TokenOut) || sw.OutBefore == nil {
		return r, nil // the proxy measured the native output itself
	}
	if r.AmountOut.Sub(r.AmountOut, sw.OutBefore).Sign() < 0 {
		r.AmountOut.SetInt64(0) // the balance shrank
	}
	return r, nil
}

// takerState is the state a swap starts from (METHODOLOGY.md section 2.2): the
// taker holds exactly what it sells and what gas units of gas cost, and has
// approved exactly what it sells to the aggregator's spender.
func takerState(b Block, sw Swap, gas uint64) State {
	funding := new(big.Int).Mul(new(big.Int).SetUint64(gas), b.GasPrice)
	funding.Add(funding, sw.Value)
	state := State{strings.ToLower(sw.Taker): {Balance: hexBig(funding)}}
	if !isNative(sw.TokenIn) {
		amount := "0x" + fmt.Sprintf("%064x", sw.AmountIn)
		state[strings.ToLower(sw.TokenIn)] = Account{
			StateDiff: map[string]string{sw.Slots.Balance: amount, sw.Slots.Allowance: amount},
		}
	}
	return state
}

// Measure sets the gas limit as a wallet does and runs the swap with it. A
// wallet asks the node's eth_estimateGas for the transaction at the latest
// block it knows, the pinned one, and sends gasLimitMultiplier × the estimate,
// at most the chain's cap. A swap whose estimate fails is a transaction the
// wallet cannot send: it counts as a revert, with the node's reason, and is not
// run. Its limit is 0.
func (s *Simulator) Measure(ctx context.Context, b Block, sw Swap) (uint64, Result, error) {
	estimate, revert, err := s.estimateGas(ctx, b, sw)
	if err != nil {
		return 0, Result{}, err
	}
	if revert != "" {
		return 0, Result{Revert: "gas estimate: " + revert}, nil
	}
	limit := gasLimit(estimate, s.gasLimitMultiplier, s.maxTxGas)
	r, err := s.Run(ctx, b, sw, limit)
	return limit, r, err
}

// estimateGas is the node's eth_estimateGas for the swap as a wallet asks for
// it: the transaction itself, sent by the taker (no proxy), at the pinned
// block, without block overrides and without the next block's pAMM state. Only
// the taker's state is set, as Run sets it: a wallet holds what it sells. The
// node searches for the smallest gas limit with which the transaction does not
// fail, up to the cap. revert is set when it fails even there.
func (s *Simulator) estimateGas(ctx context.Context, b Block, sw Swap) (gas uint64, revert string, err error) {
	call := map[string]any{
		"from":     strings.ToLower(sw.Taker),
		"to":       strings.ToLower(sw.To),
		"gas":      hexBig(new(big.Int).SetUint64(s.maxTxGas)),
		"gasPrice": hexBig(b.GasPrice),
		"value":    hexBig(sw.Value),
		"data":     fmt.Sprintf("0x%x", sw.Data),
	}
	var out string
	err = s.rpc.Call(ctx, &out, "eth_estimateGas", call, hexBig(new(big.Int).SetUint64(b.Number)), takerState(b, sw, s.maxTxGas))
	if err != nil {
		if msg, ok := executionFailed(err); ok {
			return 0, msg, nil
		}
		return 0, "", err
	}
	v, ok := parseHexBig(out)
	if !ok || !v.IsUint64() || v.Sign() == 0 {
		return 0, "", fmt.Errorf("eth_estimateGas returned %.80q", out)
	}
	return v.Uint64(), "", nil
}

// gasLimit is the limit a wallet sends a transaction with whose gas estimate
// is estimate.
func gasLimit(estimate uint64, multiplier float64, maxTxGas uint64) uint64 {
	return min(maxTxGas, uint64(math.Ceil(float64(estimate)*multiplier)))
}

// txGas turns the gas the proxy measured around its CALL into the gas of the
// swap as a transaction of its own. The CALL pays what a transaction does not:
// the cold access of the target (2,600, EIP-2929; a transaction pre-warms its
// to) and with value 9,000 less the 2,300 stipend the callee gets. The
// transaction instead pays 21,000 and its calldata (16 gas per non-zero byte,
// 4 per zero byte).
func txGas(measured uint64, data []byte, value *big.Int) uint64 {
	overhead := uint64(2_600)
	if value.Sign() > 0 {
		overhead += 9_000 - 2_300
	}
	gas := max(measured, overhead) - overhead + 21_000
	for _, b := range data {
		if b == 0 {
			gas += 4
		} else {
			gas += 16
		}
	}
	return gas
}

// executionFailed tells a node's "the call failed while executing" (the swap
// reverting or running out of gas, for eth_estimateGas at every limit up to the
// cap) apart from every other error.
func executionFailed(err error) (string, bool) {
	var re *rpc.Error
	if !errors.As(err, &re) {
		return "", false
	}
	m := strings.ToLower(re.Message)
	if re.Code == 3 || strings.Contains(m, "revert") || strings.Contains(m, "out of gas") || strings.Contains(m, "invalid opcode") ||
		strings.Contains(m, "gas required exceeds allowance") {
		return re.Message, true
	}
	return "", false
}

// CheckNode makes sure the RPC serves the configured chain and applies state
// overrides to eth_call and eth_estimateGas, and block overrides to eth_call,
// without which no simulation measures anything.
func (s *Simulator) CheckNode(ctx context.Context) error {
	var id string
	if err := s.rpc.Call(ctx, &id, "eth_chainId"); err != nil {
		return err
	}
	if v, ok := parseHexBig(id); !ok || v.Cmp(new(big.Int).SetUint64(s.chainID)) != 0 {
		return fmt.Errorf("the RPC serves chain %s, not %d", id, s.chainID)
	}
	b, err := s.Pin(ctx)
	if err != nil {
		return err
	}
	t, ok, err := s.Timestamp(ctx, b.Number)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the RPC names block %d as the latest, but does not have it", b.Number)
	}
	// A time no block has yet: a node that ignores the block overrides runs with
	// block b's. block.number is not checked: on Arbitrum chains it is the L1
	// block's.
	b.Next = &Next{Time: t + 1}

	// A plain call to an address without code succeeds and receives nothing.
	sw := Swap{
		Taker: "0x00000000000000000000000000000000000b0b01", To: "0x00000000000000000000000000000000000b0b02",
		TokenIn: config.NativeToken, TokenOut: config.NativeToken, AmountIn: new(big.Int), Data: []byte{0, 0, 0, 0}, Value: new(big.Int),
	}
	r, err := s.Run(ctx, b, sw, 100_000)
	if err != nil {
		return err
	}
	if !r.Success {
		return fmt.Errorf("a test simulation failed: %s", r.Revert)
	}
	const clock = "0x00000000000000000000000000000000000b0b03"
	var out string
	if err := s.call(ctx, &out, map[string]any{"to": clock}, b, State{clock: {Code: clockCode}}); err != nil {
		return fmt.Errorf("eth_call with block overrides: %w", err)
	}
	ret, err := hexBytes(out)
	if err != nil {
		return fmt.Errorf("eth_call with block overrides returned %.80q", out)
	}
	w, err := words(ret, 1)
	if err != nil {
		return errors.New("the RPC ignores state overrides with block overrides")
	}
	if !w[0].IsUint64() || w[0].Uint64() != b.Next.Time {
		return fmt.Errorf("the RPC ignores block overrides in eth_call: block.timestamp %s, not %d", w[0], b.Next.Time)
	}
	// The estimate of a call to a contract that reverts fails. Without its code
	// the same call is a plain transfer, which does not.
	const reverter = "0x00000000000000000000000000000000000b0b04"
	err = s.rpc.Call(ctx, &out, "eth_estimateGas", map[string]any{"to": reverter, "data": "0x"},
		hexBig(new(big.Int).SetUint64(b.Number)), State{reverter: {Code: revertCode}})
	if err == nil {
		return fmt.Errorf("the RPC ignores state overrides in eth_estimateGas: it estimates %s for a call that reverts", out)
	}
	if _, ok := executionFailed(err); !ok {
		return fmt.Errorf("eth_estimateGas with state overrides: %w", err)
	}
	return nil
}

// revertCode reverts: PUSH1 0 DUP1 REVERT.
const revertCode = "0x600080fd"

// clockCode returns block.timestamp: TIMESTAMP PUSH1 0 MSTORE PUSH1 32 PUSH1 0
// RETURN.
const clockCode = "0x4260005260206000f3"

func isNative(token string) bool { return strings.EqualFold(token, config.NativeToken) }
