// Package pamm follows the state overrides Titan's builder streams for the
// pAMM venues on Ethereum (METHODOLOGY.md, 2.2).
//
// A pAMM venue prices from a quote its maker writes on chain. The maker writes
// it for one block, in front of that block's trades, and Titan streams the state
// the write leaves behind as a state override while it builds the block. Without
// it a simulation finds the previous block's quote, which the venue refuses as
// stale, and every transaction that trades on a pAMM venue reverts or gets
// another route's price. A swap is therefore simulated in the block after the
// pinned one with the state Titan built that block with: the last state it
// streamed for the block's slot before it moved on to the next slot.
//
// A slot can switch to the next block number: when the previous slot's block
// arrives late, Titan builds on it. The higher block replaces the slot's state;
// state for the lower one is no longer what the slot builds.
//
// Not every builder puts the makers' writes into its blocks. A block gets the
// state only when it carries them (Carried); in a block without them a venue
// finds the previous block's quote, as a real transaction in it does.
package pamm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/config"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/sim"
	"github.com/gorilla/websocket"
)

const (
	streamPath   = "/ws/pamm_quote_stream_v2" // the v1 path closes with "Deprecated, please switch to ..._v2"
	snapshotPath = "/data"

	pingEvery   = 20 * time.Second
	readTimeout = 30 * time.Second // Titan sends several frames a slot
	maxFrame    = 8 << 20
	keepSlots   = 8 // slots kept for rounds that ask after the stream moved on
)

// Titan follows Titan's pAMM state stream. Run keeps it connected; State reads
// the state a block was built with from it.
type Titan struct {
	url         string // https://{host}
	genesis     uint64
	slotSeconds uint64
	http        *http.Client
	dialer      *websocket.Dialer

	mu      sync.Mutex
	slots   map[uint64]*slot // by slot number
	latest  uint64           // the newest slot the stream sent state for
	changed chan struct{}    // closed and replaced whenever slots change
}

// slot is what the stream sent for one slot: the block Titan builds in it, and
// the newest state of every maker group (a quote address) that quoted for it.
// A group that withdrew its quote has no accounts.
type slot struct {
	block  uint64
	groups map[string]group
	conn   int  // the connection that wrote it last
	final  bool // that connection saw the stream move on to a later slot
}

type group struct {
	sent  uint64 // when Titan sent the state, in nanoseconds since 1970
	state sim.State
}

func NewTitan(cfg config.Titan, blockTime time.Duration) *Titan {
	return &Titan{
		url: strings.TrimSuffix(cfg.URL, "/"), genesis: cfg.BeaconGenesis, slotSeconds: uint64(blockTime / time.Second),
		http:   &http.Client{Timeout: 5 * time.Second},
		dialer: &websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment},
		slots:  map[uint64]*slot{}, changed: make(chan struct{}),
	}
}

// State is the pAMM state that block number, with timestamp timestamp, was
// built with: the last state Titan streamed for the block's slot, every maker
// group's on top of each other. It is known once the stream moves on to a
// later slot, a second or two after the block, and State waits for that, at
// most one slot.
//
// An error means the stream does not show which state the block was built
// with: it sent none for the slot, it was disconnected when the slot ended,
// Titan built another block in the slot, or the stream did not move on in
// time. The round then cannot be simulated as the methodology says.
func (t *Titan) State(ctx context.Context, number, timestamp uint64) (sim.State, error) {
	if timestamp < t.genesis || (timestamp-t.genesis)%t.slotSeconds != 0 {
		return nil, fmt.Errorf("titan: block %d has timestamp %d, which starts no slot", number, timestamp)
	}
	want := (timestamp - t.genesis) / t.slotSeconds
	wait := time.NewTimer(time.Duration(t.slotSeconds) * time.Second)
	defer wait.Stop()
	for {
		t.mu.Lock()
		s, latest, changed := t.slots[want], t.latest, t.changed
		var state sim.State
		var err error
		switch {
		case latest <= want: // not known yet
		case s == nil:
			err = fmt.Errorf("titan: no pAMM state for slot %d (block %d), the stream is at slot %d", want, number, latest)
		case !s.final:
			err = fmt.Errorf("titan: the pAMM stream reconnected before slot %d (block %d) ended", want, number)
		case s.block != number:
			err = fmt.Errorf("titan: slot %d is block %d on Titan, block %d on the node", want, s.block, number)
		default:
			state, err = s.merged()
		}
		t.mu.Unlock()
		if state != nil || err != nil {
			return state, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait.C:
			return nil, fmt.Errorf("titan: the pAMM stream did not move on from slot %d (block %d) within a slot", want, number)
		case <-changed:
		}
	}
}

// Carried reports whether a block carries the makers' quotes, by its
// transactions' senders (sim.Simulator.Senders) and the state Titan built it
// with. A maker writes its quote with a transaction, and the state sets the
// nonce of every account that sent one: in Titan's block every maker writes.
// A block with one maker's write comes from a builder that takes the makers'
// writes, so it gets every maker's state; one without any gets none. A maker's
// write lands in front of a trade that uses it, so the block of such a builder
// that has no trade on a pAMM venue carries none.
func Carried(state sim.State, senders []string) bool {
	return slices.ContainsFunc(senders, func(sender string) bool { return state[sender].Nonce != "" })
}

// merged is the slot's groups as one override set. Groups write different
// accounts or different slots of one account (a shared quote store); two that
// set the same field to different values are an inconsistency in the stream.
// Callers hold t.mu.
func (s *slot) merged() (sim.State, error) {
	state := sim.State{}
	for _, name := range slices.Sorted(maps.Keys(s.groups)) {
		for addr, a := range s.groups[name].state {
			m, err := merge(state[addr], a)
			if err != nil {
				return nil, fmt.Errorf("titan: group %s, account %s: %w", name, addr, err)
			}
			state[addr] = m
		}
	}
	return state, nil
}

func merge(into, add sim.Account) (sim.Account, error) {
	field := func(name string, into *string, add string) error {
		if add != "" && *into != "" && *into != add {
			return fmt.Errorf("%s set to %s and %s", name, *into, add)
		}
		if add != "" {
			*into = add
		}
		return nil
	}
	slots := func(name string, into *map[string]string, add map[string]string) error {
		if add == nil {
			return nil
		}
		if *into == nil {
			*into = make(map[string]string, len(add))
		}
		for k, v := range add {
			if w, ok := (*into)[k]; ok && w != v {
				return fmt.Errorf("%s %s set to %s and %s", name, k, w, v)
			}
			(*into)[k] = v
		}
		return nil
	}
	err := errors.Join(field("balance", &into.Balance, add.Balance), field("nonce", &into.Nonce, add.Nonce),
		field("code", &into.Code, add.Code), slots("state", &into.State, add.State), slots("stateDiff", &into.StateDiff, add.StateDiff))
	if err == nil && into.State != nil && into.StateDiff != nil {
		err = errors.New("one group replaces the storage another sets slots of")
	}
	return into, err
}

// Run keeps the stream connected until ctx ends.
func (t *Titan) Run(ctx context.Context) {
	stream := "wss://" + strings.TrimPrefix(t.url, "https://") + streamPath
	backoff := time.Second
	for conn := 1; ; conn++ {
		frames, err := t.follow(ctx, stream, conn)
		if ctx.Err() != nil {
			return
		}
		if frames > 0 {
			backoff = time.Second // it was connected
		}
		slog.Warn("titan: pAMM stream disconnected, reconnecting", "err", err, "frames", frames, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

// follow reads the stream until it fails and returns how many frames it read.
// A frame carries only the groups that changed, so a connection starts with a
// snapshot of every group, which completes the slot it connected in. The
// frames sent while the snapshot loads wait in the connection; where they
// cover a group the snapshot has, they are older, and apply keeps the newer.
func (t *Titan) follow(ctx context.Context, stream string, conn int) (int, error) {
	c, _, err := t.dialer.DialContext(ctx, stream, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	c.SetReadLimit(maxFrame)
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		tick := time.NewTicker(pingEvery)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				_ = c.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			}
		}
	}()

	if err := t.snapshot(ctx, conn); err != nil {
		return 0, fmt.Errorf("snapshot: %w", err)
	}
	frames := 0
	for {
		_ = c.SetReadDeadline(time.Now().Add(readTimeout))
		_, data, err := c.ReadMessage()
		if err != nil {
			return frames, err
		}
		if err := t.apply(data, conn); err != nil {
			return frames, fmt.Errorf("frame: %w", err)
		}
		frames++
	}
}

// snapshot applies Titan's current state of every group, titan_getPammVenues.
func (t *Titan) snapshot(ctx context.Context, conn int) error {
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"titan_getPammVenues","params":[]}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url+snapshotPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxFrame)).Decode(&out); err != nil {
		return fmt.Errorf("http %d: %w", resp.StatusCode, err)
	}
	if out.Error != nil {
		return errors.New(out.Error.Message)
	}
	return t.apply(out.Result, conn)
}

// venue is one maker group in a stream frame or the snapshot.
type venue struct {
	QuoteAddress  string          `json:"quoteAddress"`
	Slot          uint64          `json:"slot"`
	BlockNumber   json.RawMessage `json:"blockNumber"` // a number or a hex string
	Timestamp     uint64          `json:"timestamp"`   // when Titan sent it, in nanoseconds
	StateOverride sim.State       `json:"stateOverride"`
}

// apply stores the groups of a frame or a snapshot, {"venues": [...]}, that
// connection conn read.
//
// Only the message's newest slot counts: the snapshot also lists the groups
// that did not quote in it, under the slot they last quoted in. A message for
// a slot older than the newest the stream sent is ignored: the state of a slot
// is what the stream sent until it moved on. A message for a newer slot makes
// the slots this connection wrote final.
func (t *Titan) apply(data []byte, conn int) error {
	var msg struct {
		Venues []venue `json:"venues"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return err
	}
	if len(msg.Venues) == 0 {
		return nil
	}
	top := slices.MaxFunc(msg.Venues, func(a, b venue) int { return cmp.Compare(a.Slot, b.Slot) }).Slot

	t.mu.Lock()
	defer t.mu.Unlock()
	if top < t.latest {
		return nil
	}
	if top > t.latest {
		for n, s := range t.slots {
			s.final = s.final || s.conn == conn
			if n+keepSlots <= top {
				delete(t.slots, n)
			}
		}
		t.latest = top
	}
	s := t.slots[top]
	for _, v := range msg.Venues {
		if v.Slot != top {
			continue
		}
		n, err := blockNumber(v.BlockNumber)
		if err != nil {
			return fmt.Errorf("venue %s: block number %s: %w", v.QuoteAddress, v.BlockNumber, err)
		}
		if s == nil || n > s.block {
			s = &slot{block: n, groups: map[string]group{}}
			t.slots[top] = s
		}
		if n < s.block {
			continue // built on a parent the slot no longer builds on
		}
		name := strings.ToLower(v.QuoteAddress)
		if v.Timestamp < s.groups[name].sent {
			continue // sent before the state the slot has, which the snapshot brought
		}
		state := make(sim.State, len(v.StateOverride))
		for addr, a := range v.StateOverride {
			state[strings.ToLower(addr)] = lowerSlots(a)
		}
		s.groups[name] = group{sent: v.Timestamp, state: state}
	}
	s.conn = conn
	close(t.changed)
	t.changed = make(chan struct{})
	return nil
}

// lowerSlots spells an account's slot keys in lower case, as the slots API
// spells the taker's: the same slot must be the same key when overrides merge.
func lowerSlots(a sim.Account) sim.Account {
	lower := func(m map[string]string) map[string]string {
		if m == nil {
			return nil
		}
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[strings.ToLower(k)] = v
		}
		return out
	}
	a.State, a.StateDiff = lower(a.State), lower(a.StateDiff)
	return a
}

func blockNumber(raw json.RawMessage) (uint64, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strconv.ParseUint(strings.TrimPrefix(s, "0x"), 16, 64)
	}
	var n uint64
	err := json.Unmarshal(raw, &n)
	return n, err
}
