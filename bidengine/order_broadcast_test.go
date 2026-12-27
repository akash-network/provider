package bidengine

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	mtypes "pkg.akt.dev/go/node/market/v1"
	mvbeta "pkg.akt.dev/go/node/market/v1beta5"
	"pkg.akt.dev/go/testutil"
	"pkg.akt.dev/go/util/pubsub"
	"pkg.akt.dev/go/util/runner"

	"github.com/akash-network/provider/event"
)

// bidBroadcast is what the tx client returns for MsgCreateBid.
type bidBroadcast struct {
	resp interface{}
	err  error
}

// testBidBroadcast replaces the successful result of the bid broadcast if set.
var testBidBroadcast *bidBroadcast

var (
	// The tx client returns a typed nil response when the node's answer is lost.
	lostResponse = bidBroadcast{resp: (*sdk.TxResponse)(nil), err: errors.New("post failed: EOF")}

	alreadyInMempool = bidBroadcast{
		resp: &sdk.TxResponse{
			Codespace: sdkerrors.ErrTxInMempoolCache.Codespace(),
			Code:      sdkerrors.ErrTxInMempoolCache.ABCICode(),
		},
		err: sdkerrors.ErrTxInMempoolCache,
	}

	failedTx = bidBroadcast{
		resp: &sdk.TxResponse{Codespace: mtypes.ErrOrderClosed.Codespace(), Code: mtypes.ErrOrderClosed.ABCICode()},
		err:  mtypes.ErrOrderClosed,
	}

	failedSimulation = bidBroadcast{
		resp: nil,
		err:  status.Error(codes.Unknown, "failed to execute message; message index: 0: order closed"),
	}
)

func isCreateBid(msgs []sdk.Msg) bool {
	_, valid := msgs[0].(*mvbeta.MsgCreateBid)
	return valid
}

// makeOrderWithBidBroadcast starts an order whose bid broadcast fails as given.
// The broadcast returns only once the test has received it from the scaffold's
// broadcasts, so set the expected bid queries before that.
func makeOrderWithBidBroadcast(t *testing.T, res bidBroadcast, timeout time.Duration, cfg *Config) (*order, orderTestScaffold) {
	prevTimeout, prevInterval := bidConfirmTimeout, bidConfirmInterval
	bidConfirmTimeout, bidConfirmInterval = timeout, 10*time.Millisecond
	testBidBroadcast = &res

	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, nil, cfg, testBidCreatedAt)

	t.Cleanup(func() {
		order.lc.ShutdownAsync(nil)
		for done := false; !done; {
			select {
			case <-scaffold.broadcasts:
			case <-order.lc.Done():
				done = true
			}
		}
		bidConfirmTimeout, bidConfirmInterval = prevTimeout, prevInterval
		testBidBroadcast = nil
	})

	return order, scaffold
}

func (s *orderTestScaffold) onBidQuery(bid *mvbeta.Bid, err error) *mock.Call {
	var resp *mvbeta.QueryBidResponse
	if bid != nil {
		resp = &mvbeta.QueryBidResponse{Bid: *bid}
	}
	return s.marketMocks.On("Bid", mock.Anything, mock.Anything).Return(resp, err)
}

func (s *orderTestScaffold) publishLeaseCreated(t *testing.T) mtypes.LeaseID {
	leaseID := mtypes.MakeLeaseID(mtypes.MakeBidID(s.orderID, s.testAddr))
	require.NoError(t, s.testBus.Publish(&mtypes.EventLeaseCreated{ID: leaseID, Price: testutil.AkashDecCoin(t, 1)}))
	return leaseID
}

func (s *orderTestScaffold) bidQueries() int {
	return len(callsOf(&s.marketMocks.Mock, "Bid"))
}

func callsOf(m *mock.Mock, method string) []mock.Call {
	var calls []mock.Call
	for _, call := range m.Calls {
		if call.Method == method {
			calls = append(calls, call)
		}
	}
	return calls
}

// A bid that is on chain although its broadcast failed can be leased, so its
// reservation has to be there when the lease is created.
func Test_BidOnChainAfterFailedBroadcastWinsLease(t *testing.T) {
	for name, res := range map[string]bidBroadcast{
		"lost response":      lostResponse,
		"already in mempool": alreadyInMempool,
	} {
		t.Run(name, func(t *testing.T) {
			order, scaffold := makeOrderWithBidBroadcast(t, res, time.Minute, nil)
			sub, err := scaffold.testBus.Subscribe()
			require.NoError(t, err)
			defer sub.Close()

			// The transaction lands after the first checks.
			scaffold.onBidQuery(nil, errTestBidNotFound).Twice()
			found := make(chan struct{})
			scaffold.onBidQuery(&mvbeta.Bid{State: mvbeta.BidOpen}, nil).Run(func(mock.Arguments) { close(found) }).Once()

			requireMsgType[*mvbeta.MsgCreateBid](t, testutil.ChannelWaitForValue(t, scaffold.broadcasts))
			testutil.ChannelWaitForClose(t, found)

			leaseID := scaffold.publishLeaseCreated(t)
			testutil.ChannelWaitForClose(t, order.lc.Done())

			scaffold.cluster.AssertNotCalled(t, "Unreserve", mock.Anything)
			requireLeaseWon(t, sub.Events(), leaseID)
		})
	}
}

// The lease can be created before the provider sees its bid on chain.
func Test_LeaseCreatedWhileConfirmingBid(t *testing.T) {
	order, scaffold := makeOrderWithBidBroadcast(t, lostResponse, time.Minute, nil)
	sub, err := scaffold.testBus.Subscribe()
	require.NoError(t, err)
	defer sub.Close()

	queried := make(chan struct{}, 1)
	scaffold.onBidQuery(nil, errTestUnavailable).Run(func(mock.Arguments) {
		select {
		case queried <- struct{}{}:
		default:
		}
	})

	testutil.ChannelWaitForValue(t, scaffold.broadcasts)
	testutil.ChannelWaitForValue(t, queried)

	leaseID := scaffold.publishLeaseCreated(t)
	testutil.ChannelWaitForClose(t, order.lc.Done())

	scaffold.cluster.AssertNotCalled(t, "Unreserve", mock.Anything)
	requireLeaseWon(t, sub.Events(), leaseID)
}

func Test_BidOnChainAfterFailedBroadcastIsClosedOnTimeout(t *testing.T) {
	order, scaffold := makeOrderWithBidBroadcast(t, lostResponse, time.Minute, &Config{BidTimeout: 100 * time.Millisecond})
	scaffold.onBidQuery(&mvbeta.Bid{State: mvbeta.BidOpen}, nil)

	requireMsgType[*mvbeta.MsgCreateBid](t, testutil.ChannelWaitForValue(t, scaffold.broadcasts))
	requireMsgType[*mvbeta.MsgCloseBid](t, testutil.ChannelWaitForValue(t, scaffold.broadcasts))
	testutil.ChannelWaitForClose(t, order.lc.Done())

	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID)
}

// A broadcast can report a failure for a bid that an earlier delivery of the
// same transaction placed.
func Test_RejectedBroadcastOfPlacedBidKeepsReservation(t *testing.T) {
	order, scaffold := makeOrderWithBidBroadcast(t, failedSimulation, time.Minute, nil)
	found := make(chan struct{})
	scaffold.onBidQuery(&mvbeta.Bid{State: mvbeta.BidActive}, nil).Run(func(mock.Arguments) { close(found) }).Once()

	testutil.ChannelWaitForValue(t, scaffold.broadcasts)
	testutil.ChannelWaitForClose(t, found)

	scaffold.publishLeaseCreated(t)
	testutil.ChannelWaitForClose(t, order.lc.Done())

	scaffold.cluster.AssertNotCalled(t, "Unreserve", mock.Anything)
}

func Test_FailedBidReleasesReservation(t *testing.T) {
	for name, tc := range map[string]struct {
		res     bidBroadcast
		timeout time.Duration
		bid     *mvbeta.Bid
		// queryFailures is the number of bid queries that fail before one is answered.
		queryFailures int
		// queries is the exact number of bid queries expected, or 0 for more than one.
		queries int
	}{
		// The chain refused the bid, so one check is enough.
		"failed transaction": {res: failedTx, timeout: time.Minute, queries: 1},
		"failed simulation":  {res: failedSimulation, timeout: time.Minute, queries: 1},
		// The transaction can still land, so the provider gives it time to.
		"lost response": {res: lostResponse, timeout: 100 * time.Millisecond},
		// Only an answer from the chain rules the bid out.
		"node down past the timeout": {res: lostResponse, queryFailures: 3, queries: 4},
		"bid lost":                   {res: lostResponse, timeout: time.Minute, bid: &mvbeta.Bid{State: mvbeta.BidLost}, queries: 1},
	} {
		t.Run(name, func(t *testing.T) {
			order, scaffold := makeOrderWithBidBroadcast(t, tc.res, tc.timeout, nil)
			if tc.queryFailures > 0 {
				scaffold.onBidQuery(nil, errTestUnavailable).Times(tc.queryFailures)
			}
			if tc.bid != nil {
				scaffold.onBidQuery(tc.bid, nil)
			} else {
				scaffold.onBidQuery(nil, errTestBidNotFound)
			}

			testutil.ChannelWaitForValue(t, scaffold.broadcasts)
			testutil.ChannelWaitForClose(t, order.lc.Done())

			if tc.queries > 0 {
				require.Equal(t, tc.queries, scaffold.bidQueries())
			} else {
				require.Greater(t, scaffold.bidQueries(), 1)
			}
			scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID)
			// There is no bid to close.
			scaffold.txClient.AssertNumberOfCalls(t, "BroadcastMsgs", 1)
		})
	}
}

// Whether the bid is on chain is still unknown at these exits, so it is closed.
func Test_ClosesUnconfirmedBidOnExit(t *testing.T) {
	for name, exit := range map[string]func(*testing.T, *order, *orderTestScaffold){
		"shutdown": func(_ *testing.T, order *order, _ *orderTestScaffold) {
			order.lc.ShutdownAsync(nil)
		},
		"lease lost": func(t *testing.T, _ *order, scaffold *orderTestScaffold) {
			lost := mtypes.MakeLeaseID(mtypes.MakeBidID(scaffold.orderID, testutil.AccAddress(t)))
			require.NoError(t, scaffold.testBus.Publish(&mtypes.EventLeaseCreated{ID: lost, Price: testutil.AkashDecCoin(t, 1)}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			order, scaffold := makeOrderWithBidBroadcast(t, lostResponse, time.Minute, nil)
			queried := make(chan struct{}, 1)
			scaffold.onBidQuery(nil, errTestBidNotFound).Run(func(mock.Arguments) {
				select {
				case queried <- struct{}{}:
				default:
				}
			})

			testutil.ChannelWaitForValue(t, scaffold.broadcasts)
			testutil.ChannelWaitForValue(t, queried)
			exit(t, order, &scaffold)

			requireMsgType[*mvbeta.MsgCloseBid](t, testutil.ChannelWaitForValue(t, scaffold.broadcasts))
			testutil.ChannelWaitForClose(t, order.lc.Done())

			scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID)
		})
	}
}

func Test_BidRejected(t *testing.T) {
	for name, tc := range map[string]struct {
		res      bidBroadcast
		rejected bool
	}{
		"lost response":      {res: lostResponse},
		"already in mempool": {res: alreadyInMempool},
		"failed transaction": {res: failedTx, rejected: true},
		"failed simulation":  {res: failedSimulation, rejected: true},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.rejected, bidRejected(runner.NewResult(tc.res.resp, tc.res.err)))
		})
	}
}

func requireLeaseWon(t *testing.T, events <-chan pubsub.Event, leaseID mtypes.LeaseID) {
	t.Helper()

	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if won, valid := ev.(event.LeaseWon); valid {
				require.Equal(t, leaseID, won.LeaseID)
				return
			}
		case <-timeout:
			t.Fatal("lease was not won")
		}
	}
}
