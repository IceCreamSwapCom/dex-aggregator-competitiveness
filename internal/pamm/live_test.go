//go:build live

package pamm

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/config"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/rpc"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/sim"
	"github.com/IceCreamSwapCom/dex-aggregator-competitiveness/internal/upstream"
)

// TestLiveTitan follows Titan's stream for a few blocks of an Ethereum node and
// checks that every pinned block's next block has the state Titan built it
// with:
//
//	RPC_1=https://ethereum-rpc.publicnode.com go test -tags live -run TestLiveTitan -v ./internal/pamm
func TestLiveTitan(t *testing.T) {
	url := os.Getenv("RPC_1")
	if url == "" {
		t.Skip("RPC_1 is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cfg := config.Titan{URL: "https://eu.data.titanbuilder.xyz", BeaconGenesis: 1606824023}
	feed := NewTitan(cfg, 12*time.Second)
	go feed.Run(ctx)

	ch := config.Chain{ID: 1, MaxTxGas: 16_777_216, BlockTime: config.Duration{Duration: 12 * time.Second}, Titan: &cfg}
	s := sim.New(rpc.New(url, upstream.NewHTTPClient()), ch, 1.5)
	if err := s.CheckNode(ctx); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		b, err := s.Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pinned := time.Now()
		ts, err := s.NextTime(ctx, b.Number)
		if err != nil {
			t.Fatal(err)
		}
		block := time.Now()
		state, err := feed.State(ctx, b.Number+1, ts)
		if err != nil {
			t.Fatal(err)
		}
		feed.mu.Lock()
		groups := len(feed.slots[(ts-cfg.BeaconGenesis)/12].groups)
		feed.mu.Unlock()
		t.Logf("block %d: block %d at %d after %v, its state %v later: %d groups, %d accounts",
			b.Number, b.Number+1, ts, block.Sub(pinned).Round(time.Millisecond), time.Since(block).Round(time.Millisecond), groups, len(state))
		if len(state) == 0 {
			t.Errorf("block %d: no pAMM state", b.Number+1)
		}
	}
}
