package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	tpubsub "github.com/troian/pubsub"

	manifest "pkg.akt.dev/go/manifest/v2beta3"
	dvbeta "pkg.akt.dev/go/node/deployment/v1beta4"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
	rtypes "pkg.akt.dev/go/node/types/resources/v1beta4"
	"pkg.akt.dev/go/node/types/unit"
	"pkg.akt.dev/go/testutil"
	"pkg.akt.dev/go/util/pubsub"

	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	cinventory "github.com/akash-network/provider/cluster/types/v1beta3/clients/inventory"
	cfromctx "github.com/akash-network/provider/cluster/types/v1beta3/fromctx"
	"github.com/akash-network/provider/operator/waiter"
	crd "github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
	"github.com/akash-network/provider/tools/fromctx"
	"github.com/akash-network/provider/tools/logging/logtest"
)

type teeInventoryClient struct {
	Client
	detect func(context.Context) ctypes.TEEPlatform
}

func (c *teeInventoryClient) DetectTEEPlatform(ctx context.Context) ctypes.TEEPlatform {
	return c.detect(ctx)
}

func startTEEInventory(t *testing.T, client Client, deployments ...ctypes.IDeployment) (*inventoryService, cinventory.NullClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	source := cinventory.NewNull(ctx, "node")
	ctx = context.WithValue(ctx, cfromctx.CtxKeyClientInventory, source)
	ctx = context.WithValue(ctx, fromctx.CtxKeyPubSub, tpubsub.New(ctx, 100))

	bus := pubsub.NewBus()
	t.Cleanup(bus.Close)
	sub, err := bus.Subscribe()
	require.NoError(t, err)
	t.Cleanup(sub.Close)

	inv, err := newInventoryService(ctx, NewDefaultConfig(), testutil.Logger(t), sub, client, waiter.NewNullWaiter(), deployments)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		select {
		case <-inv.done():
		case <-time.After(3 * time.Second):
			t.Error("inventory service did not shut down")
		}
	})
	return inv, source
}

func TestInventoryRejectsUnresolvedTEEPlatform(t *testing.T) {
	rec := logtest.New()
	is := &inventoryService{log: rec}
	state := &inventoryServiceState{inventory: statusTestInventory{}}
	group := dvbeta.GroupSpec{}
	group.Requirements.Attributes = attrtypes.Attributes{
		{
			Key:   "tee/type",
			Value: "cpu",
		},
	}
	order := testutil.LeaseID(t).OrderID()
	ch := make(chan inventoryResponse, 1)
	is.handleRequest(inventoryRequest{
		order:     order,
		resources: group,
		teeType:   ctypes.TEETypeCPU,
		ch:        ch,
	}, state)

	resp := <-ch
	require.ErrorIs(t, resp.err, errTEEPlatformUnresolved)
	require.Nil(t, resp.value)
	require.Empty(t, state.reservations)
	entries := rec.Entries()
	require.Len(t, entries, 1)
	require.Contains(t, entries[0].Msg, "TEE platform unresolved")
	require.Equal(t, order, entries[0].KV["oid"])
}

func teeOrderForInventoryTest() dvbeta.GroupSpec {
	group := makeGroupForInventoryTest(false, false, false)
	req := dvbeta.GroupSpec{Resources: group.GetResourceUnits()}
	req.Resources[0].CPU = &rtypes.CPU{Units: rtypes.NewResourceValue(100)}
	req.Resources[0].Memory = &rtypes.Memory{Quantity: rtypes.NewResourceValue(1024)}
	req.Requirements.Attributes = attrtypes.Attributes{
		{
			Key:   "tee/type",
			Value: "cpu",
		},
	}
	return req
}

func TestInventoryDiscoversTEEOnDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var probes atomic.Int32
		var labeled atomic.Bool
		client := &teeInventoryClient{
			detect: func(context.Context) ctypes.TEEPlatform {
				probes.Add(1)
				if labeled.Load() {
					return ctypes.TEEPlatformSNP
				}
				return ctypes.TEEPlatformNone
			},
		}
		inv, source := startTEEInventory(t, client)
		synctest.Wait()
		require.True(t, source.Commit(dvbeta.GroupSpec{}))
		synctest.Wait()
		ordinary := teeOrderForInventoryTest()
		ordinary.Requirements.Attributes = nil
		_, err := inv.reserve(testutil.LeaseID(t).OrderID(), ordinary)
		require.NoError(t, err)
		bad := teeOrderForInventoryTest()
		bad.Requirements.Attributes[0].Value = "bogus"
		_, err = inv.reserve(testutil.LeaseID(t).OrderID(), bad)
		require.ErrorContains(t, err, "invalid tee/type")
		require.Zero(t, probes.Load())

		request := teeOrderForInventoryTest()
		for range 2 {
			_, err = inv.reserve(testutil.LeaseID(t).OrderID(), request)
			require.ErrorIs(t, err, errTEEPlatformUnresolved)
		}
		require.Equal(t, int32(1), probes.Load())

		// A label-only change emits no inventory snapshot. Time passing
		// alone must not trigger another list either.
		labeled.Store(true)
		time.Sleep(time.Minute)
		require.Equal(t, int32(1), probes.Load())
		for range 2 {
			res, err := inv.reserve(testutil.LeaseID(t).OrderID(), request)
			require.NoError(t, err)
			params := res.ClusterParams().(crd.ReservationClusterSettings)
			require.Equal(t, ctypes.RuntimeClassKataQemuSNP, params[1].RuntimeClass)
		}
		require.Equal(t, int32(2), probes.Load())
	})
}

func TestInventorySharesTEEProbeWithoutBlockingOrdinaryOrders(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var probes atomic.Int32
	client := &teeInventoryClient{
		detect: func(ctx context.Context) ctypes.TEEPlatform {
			if probes.Add(1) == 1 {
				close(started)
			}
			select {
			case <-ctx.Done():
				return ctypes.TEEPlatformNone
			case <-release:
				return ctypes.TEEPlatformSNP
			}
		},
	}
	inv, _ := startTEEInventory(t, client)
	results := make(chan error, 3)
	for range 2 {
		order := testutil.LeaseID(t).OrderID()
		go func() {
			_, err := inv.reserve(order, teeOrderForInventoryTest())
			results <- err
		}()
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("TEE orders did not trigger discovery")
	}
	ordinary := teeOrderForInventoryTest()
	ordinary.Requirements.Attributes = nil
	order := testutil.LeaseID(t).OrderID()
	go func() {
		_, err := inv.reserve(order, ordinary)
		results <- err
	}()
	select {
	case err := <-results:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("ordinary bid stalled behind TEE discovery")
	}
	close(release)
	for range 2 {
		require.NoError(t, <-results)
	}
	require.Equal(t, int32(1), probes.Load())
}

func TestInventoryReservesRestoredSidecarBeforeDiscovery(t *testing.T) {
	group := makeGroupForInventoryTest(false, false, false)
	stored := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: &group,
		CParams: crd.ReservationClusterSettings{
			1: {
				TEEType:      "cpu",
				RuntimeClass: ctypes.RuntimeClassKataQemuSNP,
			},
		},
	}
	inv, _ := startTEEInventory(t, &nullClient{}, stored)

	// The node has 4900m free. The stored workload needs 4000m and its
	// sidecar needs 100m, even before the node advertises SNP.
	ordinary := dvbeta.GroupSpec{Resources: group.GetResourceUnits()}
	ordinary.Resources[0].CPU = &rtypes.CPU{Units: rtypes.NewResourceValue(900)}
	ordinary.Resources[0].Memory = &rtypes.Memory{Quantity: rtypes.NewResourceValue(1024)}
	_, err := inv.reserve(testutil.LeaseID(t).OrderID(), ordinary)
	require.ErrorIs(t, err, ctypes.ErrInsufficientCapacity)

	ordinary.Resources[0].CPU = &rtypes.CPU{Units: rtypes.NewResourceValue(800)}
	_, err = inv.reserve(testutil.LeaseID(t).OrderID(), ordinary)
	require.NoError(t, err)
	res, err := inv.lookup(stored.LeaseID().OrderID(), stored.ManifestGroup())
	require.NoError(t, err)
	require.Equal(t, stored.ClusterParams(), res.ClusterParams())
}

func TestInventoryReplayAfterNodeLoss(t *testing.T) {
	is := &inventoryService{
		config: NewDefaultConfig(),
		log:    logtest.New(),
	}
	state := &inventoryServiceState{
		inventory: <-cinventory.NewNull(t.Context(), "original").ResultChan(),
	}
	bid := func(group dvbeta.GroupSpec) error {
		ch := make(chan inventoryResponse, 1)
		is.handleRequest(inventoryRequest{
			order:     testutil.LeaseID(t).OrderID(),
			resources: group,
			ch:        ch,
		}, state)
		return (<-ch).err
	}

	group := makeGroupForInventoryTest(false, false, false)
	large := dvbeta.GroupSpec{Resources: group.GetResourceUnits()}
	require.NoError(t, bid(large))
	small := teeOrderForInventoryTest()
	small.Requirements.Attributes = nil

	// Neither snapshot can fit the original 4000m bid. The remaining
	// 900m is safe to offer only on a different node.
	refresh := func(name string) {
		source := cinventory.NewNull(t.Context(), name)
		require.True(t, source.Commit(large))
		state.inventory = <-source.ResultChan()
		is.replayPending(state)
	}
	refresh("original")
	require.ErrorIs(t, bid(small), ctypes.ErrInsufficientCapacity)
	refresh("survivor")
	require.NoError(t, bid(small))

	// The original bid must still be charged when its node returns.
	state.inventory = <-cinventory.NewNull(t.Context(), "original").ResultChan()
	is.replayPending(state)
	small.Resources[0].CPU.Units = rtypes.NewResourceValue(801)
	require.ErrorIs(t, bid(small), ctypes.ErrInsufficientCapacity)
	small.Resources[0].CPU.Units = rtypes.NewResourceValue(800)
	require.NoError(t, bid(small))
}

func TestInventoryReplayMissingGPUOnRestore(t *testing.T) {
	group := makeGroupForInventoryTest(false, false, false)
	group.Services[0].Resources.GPU = &rtypes.GPU{
		Units: rtypes.NewResourceValue(1),
		Attributes: attrtypes.Attributes{
			{Key: "vendor/nvidia/model/a100", Value: "true"},
		},
	}
	gpu := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: &group,
	}
	ordinary := makeGroupForInventoryTest(false, false, false)
	cpu := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: &ordinary,
	}
	inv, _ := startTEEInventory(t, &nullClient{}, gpu, cpu)
	small := teeOrderForInventoryTest()
	small.Requirements.Attributes = nil
	small.Resources[0].CPU.Units = rtypes.NewResourceValue(901)
	_, err := inv.reserve(testutil.LeaseID(t).OrderID(), small)
	require.ErrorIs(t, err, ctypes.ErrInsufficientCapacity)
	small.Resources[0].CPU.Units = rtypes.NewResourceValue(900)
	_, err = inv.reserve(testutil.LeaseID(t).OrderID(), small)
	require.NoError(t, err)
	_, err = inv.lookup(gpu.LeaseID().OrderID(), &group)
	require.NoError(t, err)
}

func TestInventoryReplayHoldsSharedStorageAfterNodeLoss(t *testing.T) {
	is := &inventoryService{
		config: NewDefaultConfig(),
		log:    logtest.New(),
	}
	order := func(class string) dvbeta.GroupSpec {
		group := teeOrderForInventoryTest()
		group.Requirements.Attributes = nil
		group.Resources[0].Storage[0].Attributes = attrtypes.Attributes{
			{Key: "persistent", Value: "true"},
			{Key: "class", Value: class},
		}
		return group
	}
	pending := newReservation(testutil.LeaseID(t).OrderID(), order("fast"))
	pending.placedNodes = map[string]bool{"gone": true}
	state := &inventoryServiceState{
		inventory:    <-cinventory.NewNull(t.Context(), "survivor").ResultChan(),
		reservations: []*reservation{pending},
	}
	is.replayPending(state)

	// Isolate the service's shared pool check with a fitter that accepts
	// either class. Only the pending reservation's class is off limits.
	state.inventory = statusTestInventory{}
	bid := func(class string) error {
		ch := make(chan inventoryResponse, 1)
		is.handleRequest(inventoryRequest{
			order:     testutil.LeaseID(t).OrderID(),
			resources: order(class),
			ch:        ch,
		}, state)
		return (<-ch).err
	}
	require.ErrorIs(t, bid("fast"), ctypes.ErrInsufficientCapacity)
	require.NoError(t, bid("standard"))
}

func TestInventoryRejectsBidsUntilPendingReservationsFit(t *testing.T) {
	group := makeGroupForInventoryTest(false, false, false)
	// The workload fits in the 31 GiB available, but its sidecar does not.
	group.Services[0].Resources.Memory.Quantity = rtypes.NewResourceValue(31*unit.Gi - 96*unit.Mi)
	stored := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: &group,
		CParams: crd.ReservationClusterSettings{
			1: {TEEType: "cpu-gpu"},
		},
	}
	inv, _ := startTEEInventory(t, &nullClient{}, stored)
	ordinary := teeOrderForInventoryTest()
	ordinary.Requirements.Attributes = nil
	order := testutil.LeaseID(t).OrderID()
	_, err := inv.reserve(order, ordinary)
	require.ErrorIs(t, err, ctypes.ErrInsufficientCapacity)
	_, err = inv.lookup(stored.LeaseID().OrderID(), &group)
	require.NoError(t, err)

	// Releasing the failed reservation must unblock bids even if the
	// inventory operator never publishes another snapshot.
	require.NoError(t, inv.unreserve(stored.LeaseID().OrderID()))
	require.Eventually(t, func() bool {
		_, err := inv.reserve(order, ordinary)
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)
}

func TestInventoryRestoresInvalidTEEWithoutLosingCapacity(t *testing.T) {
	group := makeGroupForInventoryTest(false, false, false)
	group.Services[0].Params = &manifest.ServiceParams{
		TEE: &manifest.TEEParams{
			Type:        "bogus",
			Attestation: true,
		},
	}
	stored, err := crd.NewManifest("test", testutil.LeaseID(t), &group, crd.ClusterSettings{
		SchedulerParams: []*crd.SchedulerParams{{RuntimeClass: ctypes.RuntimeClassKataQemuSNP}},
	})
	require.NoError(t, err)
	bad, err := stored.Deployment()
	require.NoError(t, err)

	validGroup := makeGroupForInventoryTest(false, false, false)
	validGroup.Services[0].Resources.CPU.Units = rtypes.NewResourceValue(100)
	validGroup.Services[0].Resources.Memory.Quantity = rtypes.NewResourceValue(1024)
	valid := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: &validGroup,
	}
	inv, source := startTEEInventory(t, &nullClient{}, bad, valid)
	_, err = inv.lookup(bad.LeaseID().OrderID(), bad.ManifestGroup())
	require.ErrorContains(t, err, "invalid stored TEE type")
	_, err = inv.lookup(valid.LeaseID().OrderID(), valid.ManifestGroup())
	require.NoError(t, err)

	// A second copy would fit on the node if the bad reservation were skipped.
	request := dvbeta.GroupSpec{Resources: group.GetResourceUnits()}
	_, err = inv.reserve(testutil.LeaseID(t).OrderID(), request)
	require.ErrorIs(t, err, ctypes.ErrInsufficientCapacity)
	status, err := inv.status(t.Context())
	require.NoError(t, err)
	require.Len(t, status.Pending, 2)
	require.NoError(t, inv.unreserve(bad.LeaseID().OrderID()))
	require.True(t, source.Commit(dvbeta.GroupSpec{}))
	next := testutil.LeaseID(t).OrderID()
	require.Eventually(t, func() bool {
		_, err := inv.reserve(next, request)
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)
}
