package cmd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"cosmossdk.io/log"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtlog "github.com/cometbft/cometbft/libs/log"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	rpcserver "github.com/cometbft/cometbft/rpc/jsonrpc/server"
	rpctypes "github.com/cometbft/cometbft/rpc/jsonrpc/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	mtypes "pkg.akt.dev/go/node/market/v1"
	"pkg.akt.dev/go/util/events"
	"pkg.akt.dev/go/util/pubsub"
)

func TestEventsServiceReplaysStartupGapAfterResultsNotReady(t *testing.T) {
	// The provider read height 100 at startup and replays nothing. By the time the
	// events service starts, the node is at 103 and cannot serve 101 yet. Every
	// block after 100 must still arrive once, in order.
	blocks := make(map[int64]*ctypes.ResultBlockResults)
	for height := int64(101); height <= 103; height++ {
		ev, err := sdk.TypedEventToEvent(&mtypes.EventLeaseClosed{
			ID: mtypes.LeaseID{
				Owner:    "akash1owner",
				DSeq:     uint64(height),
				GSeq:     1,
				OSeq:     1,
				Provider: "akash1provider",
			},
		})
		require.NoError(t, err)
		blocks[height] = &ctypes.ResultBlockResults{
			Height: height,
			TxsResults: []*abci.ExecTxResult{
				{Events: []abci.Event{abci.Event(ev)}},
			},
		}
	}

	var attempts atomic.Int64
	routes := map[string]*rpcserver.RPCFunc{
		"status": rpcserver.NewRPCFunc(func(*rpctypes.Context) (*ctypes.ResultStatus, error) {
			return &ctypes.ResultStatus{
				SyncInfo: ctypes.SyncInfo{
					LatestBlockHeight: 103,
				},
			}, nil
		}, ""),
		"block_results": rpcserver.NewRPCFunc(func(_ *rpctypes.Context, height *int64) (*ctypes.ResultBlockResults, error) {
			if height == nil || blocks[*height] == nil {
				return nil, errors.New("unexpected height")
			}
			if *height == 101 && attempts.Add(1) == 1 {
				return nil, errors.New("results not ready")
			}
			return blocks[*height], nil
		}, "height"),
	}
	mux := http.NewServeMux()
	rpcserver.RegisterRPCFuncs(mux, routes, cmtlog.NewNopLogger())
	node := httptest.NewServer(mux)
	defer node.Close()

	bus := pubsub.NewBus()
	defer bus.Close()
	sub, err := bus.Subscribe()
	require.NoError(t, err)
	defer sub.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	svc, err := newEventsService(ctx, node.URL, bus, log.NewNopLogger(),
		events.WithStartHeight(replayStartHeight(100, 1, 0)))
	require.NoError(t, err)
	defer svc.Shutdown()

	for _, height := range []uint64{101, 102, 103} {
		select {
		case raw := <-sub.Events():
			ev, ok := raw.(*mtypes.EventLeaseClosed)
			require.True(t, ok, "unexpected event %T", raw)
			require.Equal(t, height, ev.ID.DSeq)
		case <-ctx.Done():
			t.Fatalf("startup event at height %d was not delivered: %v", height, ctx.Err())
		}
	}
	require.GreaterOrEqual(t, attempts.Load(), int64(2))
	select {
	case ev := <-sub.Events():
		t.Fatalf("duplicate startup event: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}
