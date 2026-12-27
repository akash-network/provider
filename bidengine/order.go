package bidengine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/boz/go-lifecycle"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/status"

	"cosmossdk.io/log"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	atypes "pkg.akt.dev/go/node/audit/v1"
	aclient "pkg.akt.dev/go/node/client/v1beta3"
	dtypes "pkg.akt.dev/go/node/deployment/v1beta4"
	mtypes "pkg.akt.dev/go/node/market/v1"
	mvbeta "pkg.akt.dev/go/node/market/v1beta5"
	deposit "pkg.akt.dev/go/node/types/deposit/v1"
	metricsutils "pkg.akt.dev/go/util/metrics"
	"pkg.akt.dev/go/util/pubsub"
	"pkg.akt.dev/go/util/runner"

	"github.com/akash-network/provider/cluster"
	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	"github.com/akash-network/provider/event"
	"github.com/akash-network/provider/session"
)

// order manages bidding and general lifecycle handling of an order. The lifecycle includes:
type order struct {
	// orderID is the unique identifier for this order from the blockchain
	orderID mtypes.OrderID

	// cfg holds configuration parameters for bid engine (pricing, deposits, timeouts etc).
	cfg Config

	// session provides blockchain client and provider info.
	session session.Session

	// cluster interface to the provider's compute cluster for resource management.
	cluster cluster.Cluster

	// bus is the event bus for publishing lease events.
	bus pubsub.Bus

	// sub is the subscriber for receiving blockchain events.
	sub pubsub.Subscriber

	// reservationFulfilledNotify is the channel to notify when resources are reserved.
	reservationFulfilledNotify chan<- int

	// log is the logger instance
	log log.Logger

	// lc contains the lifecycle management for graceful startup/shutdown
	lc lifecycle.Lifecycle

	// pass is the service for validating provider attributes and signatures
	pass ProviderAttrSignatureService
}

var (
	pricingDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:        "provider_bid_pricing_duration",
		Help:        "",
		ConstLabels: nil,
		Buckets:     prometheus.ExponentialBuckets(150000.0, 2.0, 10.0),
	})

	bidCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_bid",
		Help: "The total number of bids created",
	}, []string{"action", "result"})

	reservationDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:        "provider_reservation_duration",
		Help:        "",
		ConstLabels: nil,
		Buckets:     prometheus.ExponentialBuckets(150000.0, 2.0, 10.0),
	})

	reservationCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_reservation",
		Help: "",
	}, []string{"action", "result"})

	shouldBidCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_should_bid",
		Help: "",
	}, []string{"result"})

	orderCompleteCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_order_complete",
		Help: "",
	}, []string{"result"})
)

func newOrder(svc *service, oid mtypes.OrderID, cfg Config, pass ProviderAttrSignatureService, checkForExistingBid bool) (*order, error) {
	return newOrderInternal(svc, oid, cfg, pass, checkForExistingBid, nil)
}

func newOrderInternal(svc *service, oid mtypes.OrderID, cfg Config, pass ProviderAttrSignatureService, checkForExistingBid bool, reservationFulfilledNotify chan<- int) (*order, error) {
	// Create a subscription that will see all events that have not been read from e.sub.Events()
	sub, err := svc.sub.Clone()
	if err != nil {
		return nil, err
	}

	session := svc.session.ForModule("bidengine-order")

	log := session.Log().With("oid", oid)

	order := &order{
		cfg:                        cfg,
		orderID:                    oid,
		session:                    session,
		cluster:                    svc.cluster,
		bus:                        svc.bus,
		sub:                        sub,
		log:                        log,
		lc:                         lifecycle.New(),
		reservationFulfilledNotify: reservationFulfilledNotify, // Normally nil in production
		pass:                       pass,
	}

	// Shut down when parent begins shutting down
	go order.lc.WatchChannel(svc.lc.ShuttingDown())

	// Run main loop in separate thread.
	go order.run(checkForExistingBid)

	// Notify parent of completion (allows drain).
	go func() {
		<-order.lc.Done()
		svc.drainch <- order
	}()

	return order, nil
}

var matchBidNotFound = regexp.MustCompile("bid not found")

var errOrderNotOpen = errors.New("order not open")

const orderCheckAttempts = 3

var orderCheckRetryDelay = 2 * time.Second

var (
	// bidConfirmTimeout is how long a bid whose broadcast result is unknown may
	// take to show up on chain.
	bidConfirmTimeout = 2 * time.Minute
	// bidConfirmInterval is the time between two checks for such a bid.
	bidConfirmInterval = 5 * time.Second
)

func (o *order) bidTimeoutEnabled() bool {
	return o.cfg.BidTimeout > time.Duration(0)
}

func (o *order) getBidTimeout() <-chan time.Time {
	if o.bidTimeoutEnabled() {
		return time.After(o.cfg.BidTimeout)
	}

	return nil
}

// bidID returns the ID of this provider's bid on the order.
func (o *order) bidID() mtypes.BidID {
	return mtypes.MakeBidID(o.orderID, o.session.Provider().Address())
}

// bidRejected reports whether a failed broadcast got an answer that rules this
// transaction out: a failed transaction result, or a failed gas simulation, the
// only step that returns a gRPC status. Any other error can hide a bid that was
// placed, and so can a transaction the node already holds in its mempool.
func bidRejected(result runner.Result) bool {
	if resp, valid := result.Value().(*sdk.TxResponse); valid && resp != nil && resp.Code != 0 {
		return resp.Codespace != sdkerrors.ErrTxInMempoolCache.Codespace() ||
			resp.Code != sdkerrors.ErrTxInMempoolCache.ABCICode()
	}

	_, valid := status.FromError(result.Error())
	return valid
}

// confirmBid looks for this provider's bid on the chain. It fails only once the
// chain answers that there is no bid and timeout has passed, or if ctx ends: a
// query that fails says nothing about the bid, so it is always repeated.
func (o *order) confirmBid(ctx context.Context, timeout time.Duration) (*mvbeta.QueryBidResponse, error) {
	deadline := time.Now().Add(timeout)
	for {
		expired := !time.Now().Before(deadline)

		bid, err := o.session.Client().Query().Market().Bid(ctx, &mvbeta.QueryBidRequest{ID: o.bidID()})
		if err == nil {
			return bid, nil
		}
		if expired && matchBidNotFound.MatchString(err.Error()) {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(bidConfirmInterval):
		}
	}
}

func (o *order) isStaleBid(bid mvbeta.Bid) bool {
	if !o.bidTimeoutEnabled() {
		return false
	}

	// This bid could be very old, compute the minimum age of the bid
	// do not try anything clever here like asking the RPC node for the current height
	// just use the height from when the session is created
	createdAtBlock := bid.GetCreatedAt()
	blockAge := o.session.CreatedAtBlockHeight() - createdAtBlock
	const minTimePerBlock = 5 * time.Second
	atLeastThisOld := time.Duration(blockAge) * minTimePerBlock
	return atLeastThisOld > o.cfg.BidTimeout
}

func (o *order) run(checkForExistingBid bool) {
	defer o.lc.ShutdownCompleted()
	ctx, cancel := context.WithCancel(context.Background())

	var (
		// Channel for receiving group details query result.
		groupch <-chan runner.Result
		// Channel for storing group details result while checking existing bid.
		storedGroupCh <-chan runner.Result
		// Channel for receiving cluster reservation result.
		clusterch <-chan runner.Result
		// Channel for receiving bid creation transaction result.
		bidch <-chan runner.Result
		// Channel for receiving the on-chain bid after its broadcast failed.
		confirmch <-chan runner.Result
		// Channel for receiving bid price calculation result.
		pricech <-chan runner.Result
		// Channel for receiving existing bid query result.
		queryBidCh <-chan runner.Result
		// Channel for receiving result of bid eligibility check.
		shouldBidCh <-chan runner.Result
		// Channel that triggers when bid timeout is reached.
		bidTimeout <-chan time.Time

		group       *dtypes.Group
		reservation ctypes.Reservation

		won bool
		msg *mvbeta.MsgCreateBid
	)

	// Begin fetching group details immediately.
	groupch = runner.Do(func() runner.Result {
		res, err := o.session.Client().Query().Deployment().Group(ctx, &dtypes.QueryGroupRequest{ID: o.orderID.GroupID()})
		return runner.NewResult(res.GetGroup(), err)
	})

	events := o.sub.Events()

	// Load existing bid if needed
	if checkForExistingBid {
		queryBidCh = runner.Do(func() runner.Result {
			market := o.session.Client().Query().Market()
			for attempt := 1; ; attempt++ {
				bid, err := market.Bid(ctx, &mvbeta.QueryBidRequest{ID: o.bidID()})
				if err == nil {
					return runner.NewResult(bid, nil)
				}
				if matchBidNotFound.MatchString(err.Error()) {
					res, oerr := market.Order(ctx, &mvbeta.QueryOrderRequest{ID: o.orderID})
					if oerr == nil {
						if res.Order.State != mvbeta.OrderOpen {
							return runner.NewResult(nil, errOrderNotOpen)
						}
						return runner.NewResult(nil, err)
					}
					err = oerr
				}
				if attempt == orderCheckAttempts {
					return runner.NewResult(nil, err)
				}
				select {
				case <-ctx.Done():
					return runner.NewResult(nil, ctx.Err())
				case <-time.After(orderCheckRetryDelay):
				}
			}
		})
		// Hide the group details result and chain events until the order is checked
		storedGroupCh = groupch
		groupch = nil
		events = nil
	}

	bidPlaced := false
loop:
	for {
		select {
		case <-o.lc.ShutdownRequest():
			break loop

		case queryBid := <-queryBidCh:
			blog := o.log.With("bid", o.bidID())
			err := queryBid.Error()
			bidFound := true
			if err != nil {
				if errors.Is(err, errOrderNotOpen) {
					blog.Debug("order no longer open")
					break loop
				}
				// Use super-advanced technique for detecting if bid is not on blockchain
				if !matchBidNotFound.MatchString(err.Error()) {
					blog.Error("could not get existing bid", "err", err, "errtype", fmt.Sprintf("%T", err))
					break loop
				}
				bidFound = false
			}

			if bidFound {
				blog.Info("found existing bid")
				bidResponse := queryBid.Value().(*mvbeta.QueryBidResponse)
				bid := bidResponse.GetBid()
				bidState := bid.GetState()
				if bidState != mvbeta.BidOpen {
					blog.Info("bid in unexpected state", "bid_state", bidState)
					break loop
				}
				bidPlaced = true

				if o.isStaleBid(bid) {
					blog.Info("found expired bid", "block_height", bid.GetCreatedAt())
					break loop
				}

				bidTimeout = o.getBidTimeout()
			}
			groupch = storedGroupCh // Allow getting the group details result now
			storedGroupCh = nil
			events = o.sub.Events()

		case ev := <-events:
			switch ev := ev.(type) {
			case *mtypes.EventLeaseCreated:
				// different group
				if !o.orderID.GroupID().Equals(ev.ID.GroupID()) {
					o.log.Debug("ignoring group", "gid", ev.ID.GroupID())
					break
				}

				// check winning provider
				if ev.ID.Provider != o.session.Provider().Address().String() {
					orderCompleteCounter.WithLabelValues("lease-lost").Inc()
					o.log.Info("lease lost", "lid", ev.ID)
					// Ensure cleanup runs MsgCloseBid: we may have already set bidPlaced, or have a
					// bid tx in flight (bidch != nil) that could land on chain; network does not auto-close
					if bidch != nil {
						bidPlaced = true
					}
					break loop
				}
				orderCompleteCounter.WithLabelValues("lease-won").Inc()

				// TODO: sanity check (price, state, etc...)
				o.log.Info("lease won", "lid", ev.ID)

				if err := o.bus.Publish(event.LeaseWon{
					LeaseID: ev.ID,
					Group:   group,
					Price:   ev.Price,
				}); err != nil {
					o.log.Error("failed to publish to event queue", "err", err)
				}
				won = true

				break loop
			case *mtypes.EventOrderClosed:
				// different deployment
				if !ev.ID.Equals(o.orderID) {
					break
				}

				o.log.Info("order closed")
				orderCompleteCounter.WithLabelValues("order-closed").Inc()
				break loop
			case *mtypes.EventBidClosed:
				if won {
					// Ignore any event after LeaseCreated
					continue
				}

				// Ignore bid closed not for this group
				if !o.orderID.GroupID().Equals(ev.ID.GroupID()) {
					break
				}

				// Ignore bid closed not for this provider
				if ev.ID.GetProvider() != o.session.Provider().String() {
					break
				}

				// Bid has been closed (possibly by someone manually closing it on the CLI)
				bidPlaced = false // bid already not on the blockchain
				orderCompleteCounter.WithLabelValues("bid-closed-external").Inc()
				break loop
			}
		case result := <-groupch:
			// Group details fetched.

			groupch = nil
			o.log.Info("group fetched")

			if err := result.Error(); err != nil {
				o.log.Error("fetching group", "err", err)
				break loop
			}

			res := result.Value().(dtypes.Group)
			group = &res

			shouldBidCh = runner.Do(func() runner.Result {
				return runner.NewResult(o.shouldBid(group))
			})

		case result := <-shouldBidCh:
			shouldBidCh = nil

			if err := result.Error(); err != nil {
				shouldBidCounter.WithLabelValues(metricsutils.FailLabel).Inc()
				o.log.Error("failure during checking should bid", "err", err)
				break loop
			}

			shouldBid := result.Value().(bool)
			if !shouldBid {
				shouldBidCounter.WithLabelValues("decline").Inc()
				o.log.Debug("declined to bid")
				break loop
			}

			shouldBidCounter.WithLabelValues("accept").Inc()
			o.log.Info("requesting reservation")
			// Begin reserving resources from cluster.
			clusterch = runner.Do(metricsutils.ObserveRunner(func() runner.Result {
				return runner.NewResult(o.cluster.Reserve(o.orderID, group))
			}, reservationDuration))

		case result := <-clusterch:
			clusterch = nil

			if err := result.Error(); err != nil {
				reservationCounter.WithLabelValues(metricsutils.OpenLabel, metricsutils.FailLabel).Inc()
				o.log.Error("reserving resources", "err", err)
				break loop
			}

			reservationCounter.WithLabelValues(metricsutils.OpenLabel, metricsutils.SuccessLabel).Inc()

			o.log.Info("Reservation fulfilled")

			// If the channel is assigned and there is capacity, write into the channel
			if o.reservationFulfilledNotify != nil {
				select {
				case o.reservationFulfilledNotify <- 0:
				default:
				}
			}

			// Resources reserved
			reservation = result.Value().(ctypes.Reservation)
			if bidPlaced {
				o.log.Info("Fulfillment already exists")
				// fulfillment already created (state recovered via queryExistingOrders)
				break
			}
			pricech = runner.Do(metricsutils.ObserveRunner(func() runner.Result {
				// Calculate price & bid
				priceReq := Request{
					Owner:              group.ID.Owner,
					GSpec:              &group.GroupSpec,
					PricePrecision:     DefaultPricePrecision,
					AllocatedResources: reservation.GetAllocatedResources(),
				}
				return runner.NewResult(o.cfg.PricingStrategy.CalculatePrice(ctx, priceReq))
			}, pricingDuration))
		case result := <-pricech:
			pricech = nil
			if err := result.Error(); err != nil {
				o.log.Error("error calculating price", "err", err)
				break loop
			}

			price := result.Value().(sdk.DecCoin)
			maxPrice := group.GroupSpec.Price()

			if maxPrice.GetDenom() != price.GetDenom() {
				o.log.Error("Unsupported Denomination", "calculated", price.String(), "max_price", maxPrice.String())
				break loop
			}

			if maxPrice.IsLT(price) {
				o.log.Info("Price too high, not bidding", "price", price.String(), "max_price", maxPrice.String())
				break loop
			}

			o.log.Debug("submitting fulfillment", "price", price)

			offer := mvbeta.ResourceOfferFromRU(reservation.GetAllocatedResources())

			// Begin submitting fulfillment
			msg = mvbeta.NewMsgCreateBid(o.bidID(), price, deposit.Deposit{
				Amount:  o.cfg.Deposit,
				Sources: deposit.Sources{deposit.SourceBalance},
			}, offer)
			msg.ReclamationWindow = o.cfg.ReclamationWindow
			bidch = runner.Do(func() runner.Result {
				return runner.NewResult(o.session.Client().Tx().BroadcastMsgs(ctx, []sdk.Msg{msg}, aclient.WithResultCodeAsError()))
			})

		case result := <-bidch:
			bidch = nil
			if err := result.Error(); err != nil {
				// The bid can be on chain even though its broadcast failed, for example
				// when the response was lost. Tenants can lease it then, so keep the
				// reservation until the chain tells whether the bid is there.
				o.log.Error("bid failed, checking for it on chain", "err", err)

				// Until then it counts as placed, so that an exit in the meantime closes it.
				bidPlaced = true

				timeout := bidConfirmTimeout
				if bidRejected(result) {
					timeout = 0
				}
				confirmch = runner.Do(func() runner.Result {
					return runner.NewResult(o.confirmBid(ctx, timeout))
				})
				break
			}

			o.log.Info("bid complete")
			bidCounter.WithLabelValues(metricsutils.OpenLabel, metricsutils.SuccessLabel).Inc()

			// Fulfillment placed.
			bidPlaced = true

			bidTimeout = o.getBidTimeout()

		case result := <-confirmch:
			confirmch = nil
			if err := result.Error(); err != nil {
				bidCounter.WithLabelValues(metricsutils.OpenLabel, metricsutils.FailLabel).Inc()
				o.log.Info("bid not placed", "err", err)
				bidPlaced = false
				break loop
			}

			bidCounter.WithLabelValues(metricsutils.OpenLabel, metricsutils.SuccessLabel).Inc()

			bid := result.Value().(*mvbeta.QueryBidResponse).GetBid()
			state := bid.GetState()
			if state != mvbeta.BidOpen && state != mvbeta.BidActive {
				o.log.Info("bid no longer open", "bid", o.bidID(), "bid_state", state)
				bidPlaced = false
				break loop
			}

			// An active bid has won the lease: its event is still on the way here.
			o.log.Info("bid found on chain", "bid", o.bidID(), "bid_state", state)

			bidTimeout = o.getBidTimeout()
		case <-bidTimeout:
			// The bid was not acted upon (e.g. lease created or deployment closed) so close it now
			o.log.Info("bid timeout, closing bid")
			orderCompleteCounter.WithLabelValues("bid-timeout").Inc()
			break loop
		}
	}

	o.log.Info("shutting down")
	o.lc.ShutdownInitiated(nil)
	o.sub.Close()

	// cancel reservation
	if !won {
		if clusterch != nil {
			result := <-clusterch
			clusterch = nil
			if result.Error() == nil {
				reservation = result.Value().(ctypes.Reservation)
			}
		}
		if reservation != nil {
			o.log.Debug("unreserving reservation")
			if err := o.cluster.Unreserve(reservation.OrderID()); err != nil {
				o.log.Error("error unreserving reservation", "err", err)
				reservationCounter.WithLabelValues("close", metricsutils.FailLabel).Inc()
			} else {
				reservationCounter.WithLabelValues("close", metricsutils.SuccessLabel).Inc()
			}
		}

		if bidPlaced {
			o.log.Debug("closing bid", "bid", o.bidID())

			msg := &mvbeta.MsgCloseBid{
				ID:     o.bidID(),
				Reason: mtypes.LeaseClosedReasonUnspecified,
			}

			_, err := o.session.Client().Tx().BroadcastMsgs(ctx, []sdk.Msg{msg}, aclient.WithResultCodeAsError())
			if err != nil {
				o.log.Error("closing bid", "err", err)
				bidCounter.WithLabelValues("close", metricsutils.FailLabel).Inc()
			} else {
				o.log.Info("bid closed", "bid", o.bidID())
				bidCounter.WithLabelValues("close", metricsutils.SuccessLabel).Inc()
			}
		}
	}
	cancel()

	// Wait for all runners to complete.
	if groupch != nil {
		<-groupch
	}
	if clusterch != nil {
		<-clusterch
	}
	if bidch != nil {
		<-bidch
	}
	if confirmch != nil {
		<-confirmch
	}
	if pricech != nil {
		<-pricech
	}
}

func (o *order) shouldBid(group *dtypes.Group) (bool, error) {
	attr, err := o.pass.GetAttributes()
	if err != nil {
		return false, err
	}

	// does provider have required attributes?
	if !group.GroupSpec.MatchAttributes(attr) {
		o.log.Debug("unable to fulfill: incompatible provider attributes")
		return false, nil
	}

	// does order have required attributes?
	if !o.cfg.Attributes.SubsetOf(group.GroupSpec.Requirements.Attributes) {
		o.log.Debug("unable to fulfill: incompatible order attributes")
		return false, nil
	}

	// does provider have required capabilities?
	if !group.GroupSpec.MatchResourcesRequirements(attr) {
		o.log.Debug("unable to fulfill: incompatible attributes for resources requirements", "wanted", group.GroupSpec, "have", attr)
		return false, nil
	}

	for _, resources := range group.GroupSpec.GetResourceUnits() {
		if len(resources.Storage) > o.cfg.MaxGroupVolumes {
			o.log.Info(fmt.Sprintf("unable to fulfill: group volumes count exceeds (%d > %d)", len(resources.Storage), o.cfg.MaxGroupVolumes))
			return false, nil
		}
	}
	signedBy := group.GroupSpec.Requirements.SignedBy
	auditors := slices.Concat(signedBy.AllOf, signedBy.AnyOf)
	if len(auditors) != 0 {
		// Check that the signature requirements are met for each attribute
		var provAttr atypes.AuditedProviders
		ownAttrs := atypes.AuditedProvider{
			Owner:      o.session.Provider().Owner,
			Auditor:    "",
			Attributes: attr,
		}
		provAttr = append(provAttr, ownAttrs)

		gotten := make(map[string]struct{})
		for _, auditor := range auditors {
			_, done := gotten[auditor]
			if done {
				continue
			}
			result, err := o.pass.GetAuditorAttributeSignatures(auditor)
			if err != nil {
				return false, err
			}
			provAttr = append(provAttr, result...)
			gotten[auditor] = struct{}{}
		}

		ok := group.GroupSpec.MatchRequirements(provAttr)
		if !ok {
			o.log.Debug("attribute signature requirements not met")
			return false, nil
		}
	}

	if err := group.GroupSpec.ValidateBasic(); err != nil {
		o.log.Error("unable to fulfill: group validation error",
			"err", err)
		return false, nil
	}
	return true, nil
}
