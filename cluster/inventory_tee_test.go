package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tpubsub "github.com/troian/pubsub"

	manifest "pkg.akt.dev/go/manifest/v2beta3"
	dvbeta "pkg.akt.dev/go/node/deployment/v1beta4"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
	rtypes "pkg.akt.dev/go/node/types/resources/v1beta4"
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
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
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

func TestInventoryDiscoversTEEOnLaterUpdate(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	first := true
	client := &teeInventoryClient{
		detect: func(ctx context.Context) ctypes.TEEPlatform {
			if first {
				first = false
				return ctypes.TEEPlatformNone
			}
			close(started)
			select {
			case <-ctx.Done():
				return ctypes.TEEPlatformNone
			case <-release:
				return ctypes.TEEPlatformSNP
			}
		},
	}
	inv, source := startTEEInventory(t, client)
	group := makeGroupForInventoryTest(false, false, false)
	request := dvbeta.GroupSpec{Resources: group.GetResourceUnits()}
	request.Requirements.Attributes = attrtypes.Attributes{
		{
			Key:   "tee/type",
			Value: "cpu",
		},
	}
	order := testutil.LeaseID(t).OrderID()
	_, err := inv.reserve(order, request)
	require.ErrorIs(t, err, errTEEPlatformUnresolved)

	// A slow node list on the next snapshot must not stall ordinary bids.
	require.True(t, source.Commit(dvbeta.GroupSpec{}))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("inventory update did not trigger TEE detection")
	}
	ordinary := dvbeta.GroupSpec{Resources: group.GetResourceUnits()}
	ordinary.Resources[0].CPU = &rtypes.CPU{Units: rtypes.NewResourceValue(100)}
	ordinary.Resources[0].Memory = &rtypes.Memory{Quantity: rtypes.NewResourceValue(1024)}
	_, err = inv.reserve(testutil.LeaseID(t).OrderID(), ordinary)
	require.NoError(t, err)
	close(release)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		res, err := inv.reserve(order, request)
		require.NoError(c, err)
		params := res.ClusterParams().(crd.ReservationClusterSettings)
		require.Equal(c, ctypes.RuntimeClassKataQemuSNP, params[1].RuntimeClass)
	}, 3*time.Second, 10*time.Millisecond)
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
