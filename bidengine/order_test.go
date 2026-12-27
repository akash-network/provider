package bidengine

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	tpubsub "github.com/troian/pubsub"
	"pkg.akt.dev/go/sdkutil"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	sdkclient "github.com/cosmos/cosmos-sdk/client"
	sdk "github.com/cosmos/cosmos-sdk/types"

	clientmocks "pkg.akt.dev/go/mocks/node/client"
	auditmocks "pkg.akt.dev/go/mocks/node/client/audit"
	deploymentmocks "pkg.akt.dev/go/mocks/node/client/deployment"
	marketmocks "pkg.akt.dev/go/mocks/node/client/market"
	providermocks "pkg.akt.dev/go/mocks/node/client/provider"
	audittypes "pkg.akt.dev/go/node/audit/v1"
	dtypes "pkg.akt.dev/go/node/deployment/v1"
	dvbeta "pkg.akt.dev/go/node/deployment/v1beta4"
	mtypes "pkg.akt.dev/go/node/market/v1"
	mvbeta "pkg.akt.dev/go/node/market/v1beta5"
	ptypes "pkg.akt.dev/go/node/provider/v1beta4"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
	"pkg.akt.dev/go/node/types/constants"
	rtypes "pkg.akt.dev/go/node/types/resources/v1beta4"
	"pkg.akt.dev/go/testutil"
	"pkg.akt.dev/go/util/pubsub"

	cmocks "github.com/akash-network/provider/mocks/cluster"
	clmocks "github.com/akash-network/provider/mocks/cluster/types"
	"github.com/akash-network/provider/operator/waiter"
	"github.com/akash-network/provider/session"
	"github.com/akash-network/provider/tools/fromctx"
	"github.com/akash-network/provider/tools/logging/logtest"
	"github.com/akash-network/provider/tools/pconfig/memory"
)

type orderTestScaffold struct {
	orderID           mtypes.OrderID
	groupID           dtypes.GroupID
	testBus           pubsub.Bus
	testAddr          sdk.AccAddress
	deploymentID      dtypes.DeploymentID
	bidID             *mtypes.BidID
	client            *clientmocks.Client
	queryClient       *clientmocks.QueryClient
	deplMocks         *deploymentmocks.QueryClient
	marketMocks       *marketmocks.QueryClient
	providerMocks     *providermocks.QueryClient
	txClient          *clientmocks.TxClient
	cluster           *cmocks.Cluster
	broadcasts        chan []sdk.Msg
	reserveCallNotify chan int
}

type testBidPricingStrategy int64

type alwaysFailsBidPricingStrategy struct {
	failure error
}

var _ BidPricingStrategy = (*testBidPricingStrategy)(nil)
var _ BidPricingStrategy = (*alwaysFailsBidPricingStrategy)(nil)

func makeMocks(s *orderTestScaffold) {
	groupResult := &dvbeta.QueryGroupResponse{}
	groupResult.Group.GroupSpec.Name = "testGroupName"
	groupResult.Group.GroupSpec.Resources = make(dvbeta.ResourceUnits, 1)

	cpu := rtypes.CPU{}
	cpu.Units = rtypes.NewResourceValue(uint64(dvbeta.GetValidationConfig().Unit.Min.CPU))

	gpu := rtypes.GPU{}
	gpu.Units = rtypes.NewResourceValue(uint64(dvbeta.GetValidationConfig().Unit.Min.GPU))

	memory := rtypes.Memory{}
	memory.Quantity = rtypes.NewResourceValue(dvbeta.GetValidationConfig().Unit.Min.Memory)

	storage := rtypes.Volumes{
		rtypes.Storage{
			Quantity: rtypes.NewResourceValue(dvbeta.GetValidationConfig().Unit.Min.Storage),
		},
	}

	clusterResources := rtypes.Resources{
		ID:      1,
		CPU:     &cpu,
		GPU:     &gpu,
		Memory:  &memory,
		Storage: storage,
	}
	price := sdk.NewInt64DecCoin(sdkutil.DenomUact, 23)
	resource := dvbeta.ResourceUnit{
		Resources: clusterResources,
		Count:     2,
		Price:     price,
	}

	groupResult.Group.GroupSpec.Resources[0] = resource

	homeDir, _ := os.MkdirTemp("", "akash-network-test-*")

	queryMocks := &clientmocks.QueryClient{}
	deplMocks := &deploymentmocks.QueryClient{}
	marketMocks := &marketmocks.QueryClient{}
	providerMocks := &providermocks.QueryClient{}

	deplMocks.On("Group", mock.Anything, mock.Anything).Return(groupResult, nil)
	marketMocks.On("Orders", mock.Anything, mock.Anything).Return(&mvbeta.QueryOrdersResponse{}, nil)
	providerMocks.On("Provider", mock.Anything, mock.Anything).Return(&ptypes.QueryProviderResponse{}, nil)

	queryMocks.On("ClientContext").Return(sdkclient.Context{HomeDir: homeDir}, nil)
	queryMocks.On("Deployment").Return(deplMocks, nil)
	queryMocks.On("Market").Return(marketMocks, nil)
	queryMocks.On("Provider").Return(providerMocks, nil)

	txMocks := &clientmocks.TxClient{}
	s.broadcasts = make(chan []sdk.Msg, 1)

	if testBidBroadcast != nil {
		// Unbuffered, so the broadcast returns only once the test has received it.
		s.broadcasts = make(chan []sdk.Msg)
		txMocks.On("BroadcastMsgs", mock.Anything, mock.MatchedBy(isCreateBid), mock.Anything).Run(func(args mock.Arguments) {
			s.broadcasts <- args.Get(1).([]sdk.Msg)
		}).Return(testBidBroadcast.resp, testBidBroadcast.err)
	}
	txMocks.On("BroadcastMsgs", mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		s.broadcasts <- args.Get(1).([]sdk.Msg)
	}).Return(&sdk.Result{}, nil)

	clientMocks := &clientmocks.Client{}
	clientMocks.On("Query").Return(queryMocks)
	clientMocks.On("Tx").Return(txMocks)

	s.client = clientMocks
	s.queryClient = queryMocks
	s.deplMocks = deplMocks
	s.marketMocks = marketMocks
	s.providerMocks = providerMocks

	s.txClient = txMocks

	mockReservation := &clmocks.Reservation{}
	mockReservation.On("OrderID").Return(s.orderID)
	mockReservation.On("Resources").Return(groupResult.Group)
	mockReservation.On("GetAllocatedResources").Return(groupResult.Group.GroupSpec.Resources)

	s.cluster = &cmocks.Cluster{}
	s.reserveCallNotify = make(chan int, 1)
	s.cluster.On("Reserve", s.orderID, &(groupResult.Group)).Run(func(_ mock.Arguments) {
		s.reserveCallNotify <- 0
		time.Sleep(time.Second) // add a delay before returning response, to test race conditions
	}).Return(mockReservation, nil)

	s.cluster.On("Unreserve", s.orderID, mock.Anything).Return(nil)
}

type nullProviderAttrSignatureService struct{}

func (nullProviderAttrSignatureService) GetAuditorAttributeSignatures(_ string) (audittypes.AuditedProviders, error) {
	return nil, nil // Return no attributes & no error
}

func (nullProviderAttrSignatureService) GetAttributes() (attrtypes.Attributes, error) {
	return nil, nil // Return no attributes & no error
}

const testBidCreatedAt = 1234556789

var testOrderState = mvbeta.OrderOpen

var (
	errTestBidNotFound = errors.New("rpc error: code = NotFound desc = invalid bid: bid not found")
	errTestUnavailable = errors.New("rpc error: code = Unavailable desc = connection refused")

	// failures returned by the Bid query before it answers; -1 fails every call
	testBidQueryFailures int
	testOrderQueryErr    error
)

func setOrderCheckFailures(t *testing.T, bidFailures int, orderErr error) {
	delay := orderCheckRetryDelay
	orderCheckRetryDelay = time.Millisecond
	testBidQueryFailures, testOrderQueryErr = bidFailures, orderErr
	t.Cleanup(func() {
		orderCheckRetryDelay = delay
		testBidQueryFailures, testOrderQueryErr = 0, nil
	})
}

func makeOrderForTest(
	t *testing.T,
	checkForExistingBid bool,
	bidState mvbeta.Bid_State,
	pricing BidPricingStrategy,
	callerConfig *Config,
	sessionHeight int64,
) (*order, orderTestScaffold, <-chan int) {
	return makeOrderForTestWithLogger(t, testutil.Logger(t), checkForExistingBid, bidState, pricing, callerConfig, sessionHeight)
}

func makeOrderForTestWithLogger(
	t *testing.T,
	myLog log.Logger,
	checkForExistingBid bool,
	bidState mvbeta.Bid_State,
	pricing BidPricingStrategy,
	callerConfig *Config,
	sessionHeight int64,
) (*order, orderTestScaffold, <-chan int) {
	if pricing == nil {
		pricing = testBidPricingStrategy(1)
		require.NotNil(t, pricing)
	}

	var scaffold orderTestScaffold
	scaffold.deploymentID = testutil.DeploymentID(t)
	scaffold.groupID = dtypes.MakeGroupID(scaffold.deploymentID, 2)
	scaffold.orderID = mtypes.MakeOrderID(scaffold.groupID, 1356326)

	makeMocks(&scaffold)

	scaffold.testAddr = testutil.AccAddress(t)

	myProvider := &ptypes.Provider{
		Owner:      scaffold.testAddr.String(),
		HostURI:    "",
		Attributes: nil,
	}
	mySession := session.New(myLog, scaffold.client, myProvider, sessionHeight)

	scaffold.testBus = pubsub.NewBus()
	var cfg Config
	if callerConfig != nil {
		cfg = *callerConfig // Copy values from caller
	}
	// Overwrite some with stuff built-in this function
	cfg.PricingStrategy = pricing
	cfg.Deposit = mvbeta.DefaultBidMinDeposit
	cfg.MaxGroupVolumes = constants.DefaultMaxGroupVolumes

	pcfg, err := memory.NewMemory()
	require.NoError(t, err)

	ctx := context.Background()
	ctx = context.WithValue(ctx, fromctx.CtxKeyPubSub, tpubsub.New(ctx, 1000))
	ctx = context.WithValue(ctx, fromctx.CtxKeyPersistentConfig, pcfg)
	myService, err := NewService(ctx, mySession, scaffold.cluster, scaffold.testBus, waiter.NewNullWaiter(), cfg)
	require.NoError(t, err)
	require.NotNil(t, myService)

	serviceCast := myService.(*service)

	if checkForExistingBid {
		bidID := mtypes.MakeBidID(scaffold.orderID, mySession.Provider().Address())
		scaffold.bidID = &bidID
		queryBidRequest := &mvbeta.QueryBidRequest{
			ID: bidID,
		}
		response := &mvbeta.QueryBidResponse{
			Bid: mvbeta.Bid{
				ID:        bidID,
				State:     bidState,
				Price:     sdk.NewInt64DecCoin(sdkutil.DenomUact, int64(testutil.RandRangeInt(100, 1000))),
				CreatedAt: testBidCreatedAt,
			},
		}
		if bidState == mvbeta.BidStateInvalid {
			switch {
			case testBidQueryFailures < 0:
				scaffold.marketMocks.On("Bid", mock.Anything, queryBidRequest).Return(nil, errTestUnavailable)
			case testBidQueryFailures > 0:
				scaffold.marketMocks.On("Bid", mock.Anything, queryBidRequest).Return(nil, errTestUnavailable).Times(testBidQueryFailures)
			}
			scaffold.marketMocks.On("Bid", mock.Anything, queryBidRequest).Return(nil, errTestBidNotFound)
			orderResponse := &mvbeta.QueryOrderResponse{Order: mvbeta.Order{ID: scaffold.orderID, State: testOrderState}}
			if testOrderQueryErr != nil {
				orderResponse = nil
			}
			scaffold.marketMocks.On("Order", mock.Anything, &mvbeta.QueryOrderRequest{ID: scaffold.orderID}).
				Return(orderResponse, testOrderQueryErr)
		} else {
			scaffold.marketMocks.On("Bid", mock.Anything, queryBidRequest).Return(response, nil)
		}
	}

	reservationFulfilledNotify := make(chan int, 1)
	order, err := newOrderInternal(serviceCast, scaffold.orderID, cfg, nullProviderAttrSignatureService{}, checkForExistingBid, reservationFulfilledNotify)

	require.NoError(t, err)
	require.NotNil(t, order)

	return order, scaffold, reservationFulfilledNotify
}

func requireMsgType[T any](t *testing.T, res interface{}) T {
	t.Helper()

	require.IsType(t, []sdk.Msg{}, res)

	msgs := res.([]sdk.Msg)
	require.Len(t, msgs, 1)
	require.IsType(t, *new(T), msgs[0])

	return msgs[0].(T)
}

func Test_BidOrderAndUnreserve(t *testing.T) {
	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

	broadcast := testutil.ChannelWaitForValue(t, scaffold.broadcasts)
	// Should have called reserve once
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	createBidMsg := requireMsgType[*mvbeta.MsgCreateBid](t, broadcast)

	require.Equal(t, createBidMsg.ID.OrderID(), scaffold.orderID)

	priceDenom := createBidMsg.Price.Denom
	require.Equal(t, sdkutil.DenomUact, priceDenom)
	priceAmount := createBidMsg.Price.Amount

	require.GreaterOrEqual(t, priceAmount.TruncateInt64(), int64(1))
	require.Less(t, priceAmount.TruncateInt64(), int64(100))

	// After the broadcast call shut the thing down
	// and then check what was broadcast
	order.lc.Shutdown(nil)

	// Should have called unreserve once, nothing happened after the bid
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)
}

func Test_BidOrderAndUnreserveOnTimeout(t *testing.T) {
	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, nil, &Config{
		BidTimeout: 5 * time.Second,
	}, testBidCreatedAt)

	broadcast := testutil.ChannelWaitForValue(t, scaffold.broadcasts)
	// Should have called reserve once
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	createBidMsg := requireMsgType[*mvbeta.MsgCreateBid](t, broadcast)

	require.Equal(t, createBidMsg.ID.OrderID(), scaffold.orderID)

	priceDenom := createBidMsg.Price.Denom
	require.Equal(t, sdkutil.DenomUact, priceDenom)
	priceAmount := createBidMsg.Price.Amount

	require.True(t, priceAmount.GT(sdkmath.LegacyNewDec(0)))
	require.True(t, priceAmount.LT(sdkmath.LegacyNewDec(100)))

	// After the broadcast call, the timeout should take effect
	// and then close the bid, unreserving capacity in the process
	broadcast = testutil.ChannelWaitForValue(t, scaffold.broadcasts)

	_ = requireMsgType[*mvbeta.MsgCloseBid](t, broadcast)

	// After the broadcast call shut down happens automatically
	order.lc.Shutdown(nil)
	select {
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting on shutdown")
	case <-order.lc.Done():
		break
	}

	// Should have called unreserve once
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)
}

func Test_BidOrderPriceTooHigh(t *testing.T) {
	pricing := testBidPricingStrategy(9999999999)
	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, pricing, nil, testBidCreatedAt)

	select {
	case <-order.lc.Done(): // Should stop on its own

	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting in test")
	}
	// Should have called reserve once
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	select {
	case <-scaffold.broadcasts:
		t.Fatal("should not have broadcast anything")
	default:
	}

	// Should have called unreserve once, nothing happened after the bid
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)

}

func Test_BidOrderAndThenClosedUnreserve(t *testing.T) {
	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

	testutil.ChannelWaitForValue(t, scaffold.broadcasts)
	// Should have called reserve once at this point
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	ev := &mtypes.EventOrderClosed{
		ID: scaffold.orderID,
	}
	err := scaffold.testBus.Publish(ev)
	require.NoError(t, err)

	// Wait for this to complete. An order close event has happened so it stops
	// on its own
	<-order.lc.Done()

	// Should have called unreserve once
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)
}

func Test_OrderCloseBeforeReserveReturn(t *testing.T) {
	order, scaffold, reservationFulfilledNotify := makeOrderForTest(t, false, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

	testutil.ChannelWaitForValue(t, scaffold.reserveCallNotify)
	// Should have called reserve once at this point
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	// reservationFulfilledNotify channel shouldn't have got any value yet because the Reserve call
	// returns after a delay of one second
	select {
	case <-reservationFulfilledNotify:
		t.Fatal("reservation shouldn't have been fulfilled")
	default:
	}

	// close the order before Reserve call returns
	ev := &mtypes.EventOrderClosed{
		ID: scaffold.orderID,
	}
	err := scaffold.testBus.Publish(ev)
	require.NoError(t, err)

	// reservationFulfilledNotify channel can't get any value now because the order close event
	// should take priority
	select {
	case <-reservationFulfilledNotify:
		t.Fatal("reservation shouldn't have been fulfilled")
	default:
	}

	// Wait for this to complete. An order close event has happened so it stops
	// on its own
	<-order.lc.Done()

	// Should have called unreserve once
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)
}

func Test_BidOrderAndThenLeaseCreated(t *testing.T) {
	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

	// Wait for the first broadcast
	broadcast := testutil.ChannelWaitForValue(t, scaffold.broadcasts)
	createBidMsg := requireMsgType[*mvbeta.MsgCreateBid](t, broadcast)

	require.Equal(t, createBidMsg.ID.OrderID(), scaffold.orderID)
	priceDenom := createBidMsg.Price.Denom
	require.Equal(t, sdkutil.DenomUact, priceDenom)
	priceAmount := createBidMsg.Price.Amount

	require.GreaterOrEqual(t, priceAmount.TruncateInt64(), int64(1))
	require.Less(t, priceAmount.TruncateInt64(), int64(100))

	leaseID := mtypes.MakeLeaseID(mtypes.MakeBidID(scaffold.orderID, scaffold.testAddr))

	ev := &mtypes.EventLeaseCreated{
		ID:    leaseID,
		Price: testutil.AkashDecCoin(t, 1),
	}

	require.Equal(t, order.orderID.GroupID(), ev.ID.GroupID())

	err := scaffold.testBus.Publish(ev)
	require.NoError(t, err)

	// Wait for this to complete. The lease has been created so it
	// stops on it own
	<-order.lc.Done()

	// Should have called reserve once
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	// Should not have called unreserve
	scaffold.cluster.AssertNotCalled(t, "Unreserve", mock.Anything, mock.Anything)
}

func Test_BidOrderAndThenLeaseCreatedForDifferentDeployment(t *testing.T) {
	t.Skip("skipping test. flapping on GH actions")

	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

	// Wait for the first broadcast
	broadcast := testutil.ChannelWaitForValue(t, scaffold.broadcasts)

	// Should have called reserve once
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	createBidMsg := requireMsgType[*mvbeta.MsgCreateBid](t, broadcast)

	require.Equal(t, createBidMsg.ID.OrderID(), scaffold.orderID)

	otherOrderID := scaffold.orderID
	otherOrderID.GSeq++
	leaseID := mtypes.MakeLeaseID(mtypes.MakeBidID(otherOrderID, scaffold.testAddr))

	ev := &mtypes.EventLeaseCreated{
		ID:    leaseID,
		Price: testutil.AkashDecCoin(t, 1),
	}

	subscriber, err := scaffold.testBus.Subscribe()
	require.NoError(t, err)
	err = scaffold.testBus.Publish(ev)
	require.NoError(t, err)

	// Wait for the event to be published
	testutil.ChannelWaitForValue(t, subscriber.Events())

	// Should not have called unreserve yet
	scaffold.cluster.AssertNotCalled(t, "Unreserve", mock.Anything, mock.Anything)

	// Shutdown after the message has been published
	order.lc.Shutdown(nil)

	// Should have called unreserve
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)

	// The last call should be a broadcast to close the bid
	txCalls := scaffold.txClient.Calls
	require.NotEqual(t, 0, len(txCalls))
	lastBroadcast := txCalls[len(txCalls)-1]
	require.Equal(t, "BroadcastMsgs", lastBroadcast.Method)

	closeBidMsg := requireMsgType[*mvbeta.MsgCloseBid](t, lastBroadcast.Arguments[1])

	expectedBidID := mtypes.MakeBidID(order.orderID, scaffold.testAddr)
	require.Equal(t, closeBidMsg.ID, expectedBidID)
}

func Test_ShouldNotBidWhenAlreadySet(t *testing.T) {
	order, scaffold, reservationFulfilledNotify := makeOrderForTest(t, true, mvbeta.BidOpen, nil, nil, testBidCreatedAt)

	// Wait for a reserve call
	testutil.ChannelWaitForValue(t, scaffold.reserveCallNotify)

	// Should have queried for the bid
	scaffold.marketMocks.AssertCalled(t, "Bid", mock.Anything, &mvbeta.QueryBidRequest{ID: *scaffold.bidID})

	// Should have called reserve once
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	// Wait for the reservation to be processed
	testutil.ChannelWaitForValue(t, reservationFulfilledNotify)

	// Close the order
	ev := &mtypes.EventOrderClosed{
		ID: scaffold.orderID,
	}

	err := scaffold.testBus.Publish(ev)
	require.NoError(t, err)

	// Wait for it to stop
	<-order.lc.Done()

	// Should have called unreserve during shutdown
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)

	var broadcast []sdk.Msg
	select {
	case broadcast = <-scaffold.broadcasts:
	default:
	}

	closeBid := requireMsgType[*mvbeta.MsgCloseBid](t, broadcast)

	require.Equal(t, closeBid.ID, *scaffold.bidID)
}

func Test_ShouldCloseBidWhenAlreadySetAndOld(t *testing.T) {
	pricing, err := MakeRandomRangePricing()
	require.NoError(t, err)
	cfg := Config{
		PricingStrategy: pricing,
		Deposit:         sdk.NewInt64Coin(sdkutil.DenomUakt, 1),
		BidTimeout:      time.Second,
		Attributes:      nil,
	}

	// The session starts well after the bid was created, as it does when a provider
	// restarts with a bid left open.
	order, scaffold, _ := makeOrderForTest(t, true, mvbeta.BidOpen, nil, &cfg, testBidCreatedAt+1000)

	testutil.ChannelWaitForClose(t, order.lc.Done())

	// Should not have called reserve
	scaffold.cluster.AssertNotCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	// Should have closed the bid
	expMsgs := []sdk.Msg{&mvbeta.MsgCloseBid{
		ID:     mtypes.MakeBidID(order.orderID, scaffold.testAddr),
		Reason: mtypes.LeaseClosedReasonUnspecified,
	}}

	scaffold.txClient.AssertCalled(t, "BroadcastMsgs", mock.Anything, expMsgs, mock.Anything)
}

// Test_IsStaleBid checks the age of a bid against the height the session started at.
// A bid found at startup was created at or before that height, so its age is the
// session height minus the bid height, at 5s per block.
func Test_IsStaleBid(t *testing.T) {
	const height = 1_000_000
	bidTimeout := 5 * time.Minute
	timeoutBlocks := int64(bidTimeout / (5 * time.Second))

	provider := &ptypes.Provider{Owner: testutil.AccAddress(t).String()}
	o := &order{
		cfg:     Config{BidTimeout: bidTimeout},
		session: session.New(testutil.Logger(t), nil, provider, height),
	}

	require.True(t, o.isStaleBid(mvbeta.Bid{CreatedAt: height - timeoutBlocks - 1}), "bid older than the bid timeout")
	require.False(t, o.isStaleBid(mvbeta.Bid{CreatedAt: height - timeoutBlocks}), "bid exactly at the bid timeout")
	require.False(t, o.isStaleBid(mvbeta.Bid{CreatedAt: height - 1}), "recent bid")
	require.False(t, o.isStaleBid(mvbeta.Bid{CreatedAt: height + 10}), "bid created after the session started")

	o.cfg.BidTimeout = 0
	require.False(t, o.isStaleBid(mvbeta.Bid{CreatedAt: 1}), "bid timeout disabled")
}

func Test_BidsOnOpenOrderWithoutBid(t *testing.T) {
	order, scaffold, reserved := makeOrderForTest(t, true, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

	select {
	case <-reserved:
	case <-time.After(5 * time.Second):
		t.Fatal("no reservation for an open order")
	}

	order.lc.Shutdown(nil)
	testutil.ChannelWaitForClose(t, order.lc.Done())
	scaffold.marketMocks.AssertCalled(t, "Order", mock.Anything, mock.Anything)
}

func Test_RetriesOrderCheckThenBids(t *testing.T) {
	setOrderCheckFailures(t, 1, nil)

	order, scaffold, reserved := makeOrderForTest(t, true, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

	select {
	case <-reserved:
	case <-time.After(5 * time.Second):
		t.Fatal("no reservation after the bid query recovered")
	}

	order.lc.Shutdown(nil)
	testutil.ChannelWaitForClose(t, order.lc.Done())
	scaffold.marketMocks.AssertNumberOfCalls(t, "Bid", 2)
}

func Test_NoBidWhileOrderCheckFails(t *testing.T) {
	for name, tc := range map[string]struct {
		bidFailures int
		orderErr    error
		query       string
	}{
		"bid query":   {bidFailures: -1, query: "Bid"},
		"order query": {orderErr: errTestUnavailable, query: "Order"},
	} {
		t.Run(name, func(t *testing.T) {
			setOrderCheckFailures(t, tc.bidFailures, tc.orderErr)

			order, scaffold, _ := makeOrderForTest(t, true, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

			testutil.ChannelWaitForClose(t, order.lc.Done())

			scaffold.marketMocks.AssertNumberOfCalls(t, tc.query, orderCheckAttempts)
			scaffold.cluster.AssertNotCalled(t, "Reserve", scaffold.orderID, mock.Anything)
			scaffold.txClient.AssertNotCalled(t, "BroadcastMsgs", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func Test_SkipsOrderNoLongerOpen(t *testing.T) {
	testOrderState = mvbeta.OrderActive
	t.Cleanup(func() { testOrderState = mvbeta.OrderOpen })

	order, scaffold, _ := makeOrderForTest(t, true, mvbeta.BidStateInvalid, nil, nil, testBidCreatedAt)

	testutil.ChannelWaitForClose(t, order.lc.Done())

	scaffold.cluster.AssertNotCalled(t, "Reserve", scaffold.orderID, mock.Anything)
	scaffold.txClient.AssertNotCalled(t, "BroadcastMsgs", mock.Anything, mock.Anything, mock.Anything)
}

func Test_BidInUnexpectedStateLogsBidID(t *testing.T) {
	rec := logtest.New()
	order, scaffold, _ := makeOrderForTestWithLogger(t, rec, true, mvbeta.BidClosed, nil, nil, testBidCreatedAt)

	testutil.ChannelWaitForClose(t, order.lc.Done())

	require.NotNil(t, scaffold.bidID)

	var found bool
	for _, e := range rec.Entries() {
		if e.Msg != "bid in unexpected state" {
			continue
		}
		found = true
		require.Equal(t, "info", e.Level)
		require.Equal(t, *scaffold.bidID, e.KV["bid"])
		require.Equal(t, scaffold.orderID, e.KV["oid"])
		require.Equal(t, mvbeta.BidClosed, e.KV["bid_state"])
	}
	require.True(t, found, "unexpected bid state was not logged")
}

func Test_BidCloseLogsBidID(t *testing.T) {
	pricing, err := MakeRandomRangePricing()
	require.NoError(t, err)
	cfg := Config{
		PricingStrategy: pricing,
		Deposit:         sdk.NewInt64Coin(sdkutil.DenomUakt, 1),
		BidTimeout:      time.Second,
	}

	rec := logtest.New()
	order, scaffold, _ := makeOrderForTestWithLogger(t, rec, true, mvbeta.BidOpen, nil, &cfg, 1)

	testutil.ChannelWaitForClose(t, order.lc.Done())

	bidID := mtypes.MakeBidID(order.orderID, scaffold.testAddr)
	logged := map[string]bool{}
	for _, e := range rec.Entries() {
		if e.Msg == "closing bid" || e.Msg == "bid closed" {
			logged[e.Msg] = true
			require.Equal(t, bidID, e.KV["bid"], e.Msg)
			require.Equal(t, order.orderID, e.KV["oid"], e.Msg)
		}
	}
	require.True(t, logged["closing bid"], "closing bid not logged")
	require.True(t, logged["bid closed"], "bid closed not logged")
}

func Test_ShouldExitWhenAlreadySetAndLost(t *testing.T) {
	pricing, err := MakeRandomRangePricing()
	require.NoError(t, err)
	cfg := Config{
		PricingStrategy: pricing,
		Deposit:         sdk.NewInt64Coin(sdkutil.DenomUakt, 1),
		BidTimeout:      time.Minute,
		Attributes:      nil,
	}

	order, scaffold, _ := makeOrderForTest(t, true, mvbeta.BidLost, nil, &cfg, testBidCreatedAt)

	testutil.ChannelWaitForClose(t, order.lc.Done())

	// Should not have called reserve
	scaffold.cluster.AssertNotCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	// Should not have closed the bid
	expMsgs := &mvbeta.MsgCloseBid{
		ID: mtypes.MakeBidID(order.orderID, scaffold.testAddr),
	}

	scaffold.txClient.AssertNotCalled(t, "BroadcastMsgs", mock.Anything, expMsgs, mock.Anything)
}

func Test_ShouldCloseBidWhenAlreadySetAndThenTimeout(t *testing.T) {
	pricing, err := MakeRandomRangePricing()
	require.NoError(t, err)
	cfg := Config{
		PricingStrategy: pricing,
		Deposit:         sdk.NewInt64Coin(sdkutil.DenomUakt, 1),
		BidTimeout:      6 * time.Second,
		Attributes:      nil,
	}

	order, scaffold, _ := makeOrderForTest(t, true, mvbeta.BidOpen, nil, &cfg, testBidCreatedAt)

	testutil.ChannelWaitForClose(t, order.lc.Done())

	// Should have called reserve
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	// Should have closed the bid
	expMsgs := []sdk.Msg{
		&mvbeta.MsgCloseBid{
			ID:     mtypes.MakeBidID(order.orderID, scaffold.testAddr),
			Reason: mtypes.LeaseClosedReasonUnspecified,
		},
	}
	scaffold.txClient.AssertCalled(t, "BroadcastMsgs", mock.Anything, expMsgs, mock.Anything)

	// Should have called unreserve
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID)
}

func Test_ShouldRecognizeLeaseCreatedIfBiddingIsSkipped(t *testing.T) {
	order, scaffold, _ := makeOrderForTest(t, true, mvbeta.BidOpen, nil, nil, testBidCreatedAt)

	// Wait for a reserve call
	testutil.ChannelWaitForValue(t, scaffold.reserveCallNotify)

	// Should have called reserve once
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	// Should not have called unreserve
	scaffold.cluster.AssertNotCalled(t, "Unreserve", mock.Anything, mock.Anything)

	leaseID := mtypes.MakeLeaseID(mtypes.MakeBidID(scaffold.orderID, scaffold.testAddr))

	ev := &mtypes.EventLeaseCreated{
		ID:    leaseID,
		Price: testutil.AkashDecCoin(t, 1),
	}

	err := scaffold.testBus.Publish(ev)
	require.NoError(t, err)

	// Wait for it to stop
	<-order.lc.Done()

	// Should not have called unreserve during shutdown
	scaffold.cluster.AssertNotCalled(t, "Unreserve", mock.Anything, mock.Anything)

	var broadcast []sdk.Msg

	select {
	case broadcast = <-scaffold.broadcasts:
	default:
	}
	// Should never have broadcast
	require.Nil(t, broadcast)
}

func (tbps testBidPricingStrategy) CalculatePrice(_ context.Context, _ Request) (sdk.DecCoin, error) {
	return sdk.NewInt64DecCoin(sdkutil.DenomUact, int64(tbps)), nil
}

func Test_BidOrderUsesBidPricingStrategy(t *testing.T) {
	expectedBid := int64(37)
	// Create a test strategy that gives a fixed price
	pricing := testBidPricingStrategy(expectedBid)
	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, pricing, nil, testBidCreatedAt)

	broadcast := testutil.ChannelWaitForValue(t, scaffold.broadcasts)
	createBidMsg := requireMsgType[*mvbeta.MsgCreateBid](t, broadcast)

	require.Equal(t, createBidMsg.ID.OrderID(), scaffold.orderID)

	priceDenom := createBidMsg.Price.Denom
	require.Equal(t, sdkutil.DenomUact, priceDenom)
	priceAmount := createBidMsg.Price.Amount

	require.Equal(t, priceAmount, sdkmath.LegacyNewDec(expectedBid))

	// After the broadcast call shut the thing down
	// and then check what was broadcast
	order.lc.Shutdown(nil)

	// Should have called unreserve once, nothing happened after the bid
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)
}

func (afbps alwaysFailsBidPricingStrategy) CalculatePrice(_ context.Context, _ Request) (sdk.DecCoin, error) {
	return sdk.DecCoin{}, afbps.failure
}

var errBidPricingAlwaysFails = errors.New("bid pricing fail in test")

func Test_BidOrderFailsAndAborts(t *testing.T) {
	// Create a test strategy that gives a fixed price
	pricing := alwaysFailsBidPricingStrategy{failure: errBidPricingAlwaysFails}
	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, pricing, nil, testBidCreatedAt)

	<-order.lc.Done() // Stops whenever the bid pricing is called and returns an errro

	// Should have called reserve once
	scaffold.cluster.AssertCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	var broadcast []sdk.Msg

	select {
	case broadcast = <-scaffold.broadcasts:
	default:
	}
	// Should never have broadcast since bid pricing failed
	require.Nil(t, broadcast)

	// Should have called unreserve once, nothing happened after the bid
	scaffold.cluster.AssertCalled(t, "Unreserve", scaffold.orderID, mock.Anything)
}

func Test_BidOrderPricingFailureLogsUnderlyingError(t *testing.T) {
	pricing := alwaysFailsBidPricingStrategy{failure: errBidPricingAlwaysFails}
	rec := logtest.New()
	order, _, _ := makeOrderForTestWithLogger(t, rec, false, mvbeta.BidStateInvalid, pricing, nil, testBidCreatedAt)

	<-order.lc.Done()

	var found bool
	for _, e := range rec.Entries() {
		if e.Msg != "error calculating price" {
			continue
		}
		found = true
		require.Equal(t, "error", e.Level)
		err, ok := e.KV["err"].(error)
		require.True(t, ok, "err must hold the error, got %T", e.KV["err"])
		require.ErrorIs(t, err, errBidPricingAlwaysFails)
	}
	require.True(t, found, "pricing failure was not logged")
}

func TestShouldBidUsesCurrentProviderAttributes(t *testing.T) {
	scaffold := setupProviderAttributesTestScaffold(t, time.Hour, func(s *providerAttributesTestScaffold) *clientmocks.QueryClient {
		s.provider.Attributes = providerRegion("old")
		client := &clientmocks.QueryClient{}
		providers := &providermocks.QueryClient{}
		client.On("Provider").Return(providers, nil)
		response := &ptypes.QueryProviderResponse{}
		response.Provider.Attributes = providerRegion("new")
		providers.On("Provider", mock.Anything, mock.Anything).Return(response, nil).Once()
		auditors := &auditmocks.QueryClient{}
		client.On("Audit").Return(auditors, nil)
		auditors.On("ProviderAuditorAttributes", mock.Anything, mock.Anything).Return(&audittypes.QueryProvidersResponse{
			Providers: audittypes.AuditedProviders{
				{
					Owner:      s.provider.Owner,
					Auditor:    s.auditorAddr.String(),
					Attributes: providerRegion("new"),
				},
			},
		}, nil).Once()
		return client
	})
	defer scaffold.stop(t)

	o := &order{
		session: scaffold.s,
		log:     scaffold.s.Log(),
		pass:    scaffold.service,
		cfg:     Config{MaxGroupVolumes: constants.DefaultMaxGroupVolumes},
	}
	group := dvbeta.Group{GroupSpec: testutil.GroupSpec(t)}
	group.GroupSpec.Requirements.Attributes = providerRegion("new")
	bid, err := o.shouldBid(&group)
	require.NoError(t, err)
	require.True(t, bid)

	group.GroupSpec.Requirements.SignedBy.AllOf = []string{scaffold.auditorAddr.String()}
	bid, err = o.shouldBid(&group)
	require.NoError(t, err)
	require.True(t, bid)

	group.GroupSpec.Requirements.SignedBy.AllOf = nil
	group.GroupSpec.Requirements.Attributes = providerRegion("old")
	bid, err = o.shouldBid(&group)
	require.NoError(t, err)
	require.False(t, bid)
}

func Test_ShouldntBidIfOrderAttrsDontMatch(t *testing.T) {
	// Create a config that only bids on orders with given attributes
	cfg := &Config{Attributes: attrtypes.Attributes{
		{
			Key:   "owner",
			Value: "me",
		},
	}}
	order, scaffold, _ := makeOrderForTest(t, false, mvbeta.BidStateInvalid, nil, cfg, testBidCreatedAt)

	<-order.lc.Done() // Stops whenever it figures it shouldn't bid

	// Should not have called reserve ever
	scaffold.cluster.AssertNotCalled(t, "Reserve", scaffold.orderID, mock.Anything)

	var broadcast []sdk.Msg

	select {
	case broadcast = <-scaffold.broadcasts:
	default:
	}
	// Should never have broadcast since bid was declined
	require.Nil(t, broadcast)

	// Should not have called unreserve ever, as nothing was ever reserved
	scaffold.cluster.AssertNotCalled(t, "Unreserve", scaffold.orderID, mock.Anything)
}

// TODO - add test failing the call to Broadcast on TxClient and
// and then confirm that the reservation is cancelled
