package pamm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/config"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/sim"
	"github.com/gorilla/websocket"
)

const (
	store = "0xda7afeed021eafc1c1af9c362de477dad0396b81" // a quote store several makers write
	g1    = "0xaaaa000000000000000000000000000000000001"
	g2    = "0xaaaa000000000000000000000000000000000002"
	g3    = "0xaaaa000000000000000000000000000000000003"
)

func feed(url string) *Titan {
	return NewTitan(config.Titan{URL: url, BeaconGenesis: 1000}, 12*time.Second)
}

// at is the timestamp of a block in slot s.
func at(s uint64) uint64 { return 1000 + 12*s }

// frame is a stream frame or the snapshot's result: one venue per group, all
// sent at time sent.
func frame(block any, slot, sent uint64, groups map[string]sim.State) []byte {
	var venues []map[string]any
	for quote, state := range groups {
		venues = append(venues, map[string]any{"quoteAddress": quote, "maker": "m", "slot": slot, "blockNumber": block, "timestamp": sent,
			"stateOverride": state, "pairSequences": json.RawMessage(`[123456789012345678901234567890123456789012345678901234567890]`)})
	}
	b, _ := json.Marshal(map[string]any{"venues": venues})
	return b
}

func mustApply(t *testing.T, f *Titan, conn int, data []byte) {
	t.Helper()
	if err := f.apply(data, conn); err != nil {
		t.Fatal(err)
	}
}

// A block's state is the last one the stream sent for its slot: every group's
// newest, on top of each other. A group carries over within the slot, a
// withdrawn one adds nothing, and the next slot starts empty.
func TestState(t *testing.T) {
	f := feed("https://titan.test")
	mustApply(t, f, 1, frame("0x65", 7, 1, map[string]sim.State{
		"0xAAAA000000000000000000000000000000000001": {
			store: {StateDiff: map[string]string{"0xAB": "0x01"}},
			"0x1111111111111111111111111111111111111111": {Balance: "0x5", Nonce: "0x1"},
		},
		g2: {store: {StateDiff: map[string]string{"0xcd": "0x02"}}},
	}))
	// a later frame: group 2 requotes, group 3 withdraws, group 1 is not in it
	mustApply(t, f, 1, frame(101, 7, 2, map[string]sim.State{
		g2: {store: {StateDiff: map[string]string{"0xcd": "0x03"}}},
		g3: {},
	}))
	// the stream moves on to slot 8
	mustApply(t, f, 1, frame(102, 8, 3, map[string]sim.State{g2: {store: {StateDiff: map[string]string{"0xcd": "0x04"}}}}))
	// a late frame for slot 7 does not change what the block was built with
	mustApply(t, f, 1, frame(101, 7, 4, map[string]sim.State{g2: {store: {StateDiff: map[string]string{"0xcd": "0x09"}}}}))

	state, err := f.State(context.Background(), 101, at(7))
	want := sim.State{
		store: {StateDiff: map[string]string{"0xab": "0x01", "0xcd": "0x03"}},
		"0x1111111111111111111111111111111111111111": {Balance: "0x5", Nonce: "0x1"},
	}
	if err != nil || !reflect.DeepEqual(state, want) {
		t.Errorf("State(101) = %+v, %v, want %+v", state, err, want)
	}

	// Slot 8 starts without the groups of slot 7; it is not over yet.
	mustApply(t, f, 1, frame(103, 9, 5, map[string]sim.State{g1: {}}))
	if state, err := f.State(context.Background(), 102, at(8)); err != nil || len(state) != 1 || state[store].StateDiff["0xcd"] != "0x04" {
		t.Errorf("State(102) = %+v, %v", state, err)
	}

	for name, tc := range map[string]struct {
		number, time uint64
		want         string
	}{
		"not a slot's time":   {101, at(7) + 1, "starts no slot"},
		"no state":            {100, at(6), "no pAMM state"},
		"another block":       {100, at(7), "is block 101 on Titan"},
		"before the snapshot": {90, at(1), "no pAMM state"},
	} {
		if _, err := f.State(context.Background(), tc.number, tc.time); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// Old slots go.
	mustApply(t, f, 1, frame(110, 7+keepSlots, 6, map[string]sim.State{g1: {}}))
	if _, err := f.State(context.Background(), 101, at(7)); err == nil {
		t.Error("an expired slot still has a state")
	}
}

// A slot is final only if the connection that wrote it last saw the stream
// move on. A reconnect in the same slot completes it with its snapshot.
func TestStateReconnect(t *testing.T) {
	f := feed("https://titan.test")
	mustApply(t, f, 1, frame(101, 7, 1, map[string]sim.State{g1: {store: {Nonce: "0x1"}}}))
	mustApply(t, f, 2, frame(102, 8, 2, map[string]sim.State{g1: {store: {Nonce: "0x2"}}})) // connection 1 dropped
	if _, err := f.State(context.Background(), 101, at(7)); err == nil || !strings.Contains(err.Error(), "reconnected") {
		t.Errorf("a slot another connection moved on from: %v", err)
	}
	mustApply(t, f, 3, frame(102, 8, 3, map[string]sim.State{g1: {store: {Nonce: "0x3"}}})) // connection 2 dropped, 3's snapshot
	mustApply(t, f, 3, frame(103, 9, 4, map[string]sim.State{g1: {}}))
	if state, err := f.State(context.Background(), 102, at(8)); err != nil || state[store].Nonce != "0x3" {
		t.Errorf("State(102) = %+v, %v", state, err)
	}
}

// The snapshot lists every group, the ones that did not quote in the current
// slot under the slot they last quoted in, and frames that waited in the
// connection while it loaded can be older than it.
func TestStateSnapshot(t *testing.T) {
	f := feed("https://titan.test")
	snapshot := frame(101, 7, 10, map[string]sim.State{g1: {store: {Nonce: "0x1"}}})
	var msg struct {
		Venues []json.RawMessage `json:"venues"`
	}
	_ = json.Unmarshal(snapshot, &msg)
	var old struct {
		Venues []json.RawMessage `json:"venues"`
	}
	_ = json.Unmarshal(frame(100, 6, 5, map[string]sim.State{g2: {store: {Code: "0x00"}}}), &old)
	b, _ := json.Marshal(map[string]any{"venues": append(old.Venues, msg.Venues...)})
	mustApply(t, f, 1, b)
	mustApply(t, f, 1, frame(101, 7, 9, map[string]sim.State{g1: {store: {Nonce: "0x0"}}, g3: {store: {Balance: "0x3"}}}))
	mustApply(t, f, 1, frame(102, 8, 11, map[string]sim.State{g1: {}}))
	want := sim.State{store: {Nonce: "0x1", Balance: "0x3"}}
	if state, err := f.State(context.Background(), 101, at(7)); err != nil || !reflect.DeepEqual(state, want) {
		t.Errorf("State = %+v, %v, want %+v", state, err, want)
	}
	if _, err := f.State(context.Background(), 100, at(6)); err == nil {
		t.Error("the snapshot's older slot counts")
	}
}

// Two groups that set the same field to different values are an error, and so
// are two groups of one slot that build different blocks.
func TestStateConflict(t *testing.T) {
	f := feed("https://titan.test")
	mustApply(t, f, 1, frame(101, 7, 1, map[string]sim.State{
		g1: {store: {StateDiff: map[string]string{"0x01": "0x01"}}},
		g2: {store: {StateDiff: map[string]string{"0x01": "0x02"}}},
	}))
	mustApply(t, f, 1, frame(102, 8, 2, map[string]sim.State{g1: {}}))
	if _, err := f.State(context.Background(), 101, at(7)); err == nil || !strings.Contains(err.Error(), "0x01") {
		t.Errorf("conflict: %v", err)
	}
}

// A slot that switches to a higher block, when the previous block arrives late,
// builds that block with the state streamed for it alone; later state for the
// lower block is stale.
func TestStateNextBlock(t *testing.T) {
	f := feed("https://titan.test")
	mustApply(t, f, 1, frame(101, 7, 1, map[string]sim.State{
		g1: {store: {StateDiff: map[string]string{"0x01": "0x01"}}},
		g2: {store: {StateDiff: map[string]string{"0x02": "0x01"}}},
	}))
	mustApply(t, f, 1, frame(102, 7, 2, map[string]sim.State{g1: {store: {StateDiff: map[string]string{"0x01": "0x02"}}}}))
	mustApply(t, f, 1, frame(101, 7, 3, map[string]sim.State{g2: {store: {StateDiff: map[string]string{"0x02": "0x03"}}}}))
	mustApply(t, f, 1, frame(103, 8, 4, map[string]sim.State{g1: {}}))
	state, err := f.State(context.Background(), 102, at(7))
	if want := (sim.State{store: {StateDiff: map[string]string{"0x01": "0x02"}}}); err != nil || !reflect.DeepEqual(state, want) {
		t.Errorf("State = %+v, %v", state, err)
	}
	if _, err := f.State(context.Background(), 101, at(7)); err == nil || !strings.Contains(err.Error(), "block 102 on Titan") {
		t.Errorf("State for the lower block: %v", err)
	}
}

// State waits for the stream to move on from the block's slot, at most a slot.
func TestStateWaits(t *testing.T) {
	f := feed("https://titan.test")
	mustApply(t, f, 1, frame(101, 7, 1, map[string]sim.State{g1: {store: {Nonce: "0x1"}}}))
	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = f.apply(frame(101, 7, 2, map[string]sim.State{g1: {store: {Nonce: "0x2"}}}), 1)
		time.Sleep(10 * time.Millisecond)
		_ = f.apply(frame(102, 8, 3, map[string]sim.State{g1: {}}), 1)
	}()
	if state, err := f.State(context.Background(), 101, at(7)); err != nil || state[store].Nonce != "0x2" {
		t.Errorf("State = %+v, %v", state, err)
	}

	f.slotSeconds = 1 // a short slot, for the test; the genesis stays a slot start
	f.genesis = 0
	start := time.Now()
	if _, err := f.State(context.Background(), 200, 200); err == nil || !strings.Contains(err.Error(), "did not move on") {
		t.Errorf("State for a slot the stream never left: %v", err)
	}
	if d := time.Since(start); d < time.Second || d > 3*time.Second {
		t.Errorf("waited %v, not a slot", d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.State(ctx, 200, 200); err != context.Canceled {
		t.Errorf("State with a cancelled context: %v", err)
	}
}

// Run fills the state in from the snapshot and keeps it current from the
// stream.
func TestRun(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case snapshotPath:
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Method != "titan_getPammVenues" {
				t.Errorf("snapshot method %s", req.Method)
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, frame("0x65", 7, 1, map[string]sim.State{
				g1: {store: {StateDiff: map[string]string{"0x01": "0x01"}}},
			}))
		case streamPath:
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.WriteMessage(websocket.TextMessage, frame(101, 7, 2, map[string]sim.State{
				g2: {store: {StateDiff: map[string]string{"0x02": "0x02"}}},
			}))
			_ = conn.WriteMessage(websocket.TextMessage, frame(102, 8, 3, map[string]sim.State{g1: {}}))
			_, _, _ = conn.ReadMessage() // until the client goes
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	f := feed(srv.URL)
	f.http = srv.Client()
	f.dialer.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go f.Run(ctx)
	state, err := f.State(ctx, 101, at(7))
	if err != nil || len(state[store].StateDiff) != 2 {
		t.Errorf("State = %+v, %v", state, err)
	}
}

// A block carries the makers' quotes when one of its transactions is sent by an
// account whose nonce Titan's state sets: a maker's write. An account the state
// only gives storage is a quote store, not a sender.
func TestCarried(t *testing.T) {
	const signer = "0xbbbb000000000000000000000000000000000001"
	state := sim.State{
		store:  {StateDiff: map[string]string{"0x01": "0x02"}},
		signer: {Balance: "0x10", Nonce: "0x5"},
	}
	for _, c := range []struct {
		senders []string
		want    bool
	}{
		{[]string{g1, signer, g2}, true},
		{[]string{g1, g2}, false},
		{[]string{store}, false},
		{nil, false},
	} {
		if got := Carried(state, c.senders); got != c.want {
			t.Errorf("senders %v: carried %t, want %t", c.senders, got, c.want)
		}
	}
	if Carried(nil, []string{signer}) {
		t.Error("a block carried the quotes of a state without makers")
	}
}
