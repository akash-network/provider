package inventory

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	inventoryV1 "pkg.akt.dev/go/inventory/v1"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
	"pkg.akt.dev/go/node/types/unit"

	"github.com/akash-network/provider/cluster/kube/builder"
	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	crd "github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
)

func TestReplayReservesTEESidecarsWithoutSelectingRuntime(t *testing.T) {
	for _, tc := range []struct {
		teeType ctypes.TEEType
		gpus    uint64
		memory  int64
	}{
		{teeType: ctypes.TEETypeCPU, memory: builder.SidecarMemoryLimitBytes},
		{teeType: ctypes.TEETypeCPUGPU, gpus: 1, memory: builder.SidecarGPUMemoryLimitBytes},
	} {
		t.Run(string(tc.teeType), func(t *testing.T) {
			cluster := interconnectGroupCluster(1)
			inv := newInventory(cluster)
			res := multipleReplicasGenReservations(500, tc.gpus, 2)
			require.NoError(t, inv.Adjust(res, ctypes.WithReservationReplay(tc.teeType)))
			require.Nil(t, res.ClusterParams())
			require.Nil(t, res.GetAllocatedResources())

			used := inv.Snapshot().Nodes[0].Resources
			require.Equal(t, 2*(500+builder.SidecarCPULimitMillicores), used.CPU.Quantity.Allocated.MilliValue())
			require.Equal(t, 2*(16*unit.Gi+tc.memory), used.Memory.Quantity.Allocated.Value())

			// An actual bid must choose a runtime and consume the same capacity.
			live := newInventory(cluster)
			require.NoError(t, live.Adjust(res, ctypes.WithTEEType(tc.teeType), ctypes.WithTEEPlatform(ctypes.TEEPlatformSNP)))
			params := res.ClusterParams().(crd.ReservationClusterSettings)
			require.True(t, params[1].RuntimeClass.Is(ctypes.WithSNP()))
			require.Equal(t, inv.Snapshot(), live.Snapshot())
		})
	}
}

func TestReplayKeepsOfferedGPUAndInterconnect(t *testing.T) {
	cluster := interconnectGroupCluster(2)
	first := &cluster.Nodes[0].Resources
	for i := range first.GPU.Info {
		first.GPU.Info[i].Name = "t4"
	}
	first.CPU.Quantity.Allocated.SetMilli(first.CPU.Quantity.Allocatable.MilliValue())
	cluster.Nodes[1].Resources.GPU.Quantity.Allocated.Set(7)
	res := multipleReplicasGenReservations(500, 1, 1)
	res.resources.Resources[0].GPU.Attributes = attrtypes.Attributes{
		{Key: "vendor/nvidia/model/*", Value: "true"},
		{Key: AttributeGPUInterconnectGroupKey, Value: "auto"},
	}
	require.NoError(t, newInventory(cluster).Adjust(res))
	params := res.ClusterParams().(crd.ReservationClusterSettings)
	require.Equal(t, "a100", params[1].Resources.GPU.Model)

	// Freeing CPU on the earlier T4 node must not move the A100 offer.
	first.CPU.Quantity.Allocated.SetMilli(0)
	inv := newInventory(cluster)
	require.NoError(t, inv.Adjust(res, ctypes.WithReservationReplay(ctypes.TEETypeNone)))
	nodes := inv.Snapshot().Nodes
	require.Zero(t, nodes[0].Resources.GPU.Quantity.Allocated.Value())
	require.Equal(t, int64(8), nodes[1].Resources.GPU.Quantity.Allocated.Value())
	require.Equal(t, int64(1), nodes[1].Resources.GPUInterconnect.Allocated.Value())
	require.ErrorIs(t, inv.Adjust(multipleReplicasGenReservations(500, 1, 1)), ctypes.ErrInsufficientCapacity)
	require.Equal(t, "vendor/nvidia/model/a100", res.GetAllocatedResources()[0].GPU.Attributes[0].Key)

	// Even another A100 must expose the originally selected interconnect.
	for i := range first.GPU.Info {
		first.GPU.Info[i].Name = "a100"
	}
	cluster.Nodes[0].Capabilities.InterconnectFabric = "roce"
	inv = newInventory(cluster)
	require.NoError(t, inv.Adjust(res, ctypes.WithReservationReplay(ctypes.TEETypeNone)))
	require.Zero(t, inv.Snapshot().Nodes[0].Resources.GPU.Quantity.Allocated.Value())
}

func TestAdjustSkipsHeldNodesAcrossReplicas(t *testing.T) {
	inv := newInventory(interconnectGroupCluster(3))
	selected := make(map[string]bool)
	excluded := map[string]bool{"ic-a": true}
	res := multipleReplicasGenReservations(500, 8, 2)
	require.NoError(t, inv.Adjust(res, ctypes.WithNodeSelection(excluded, selected)))
	require.Equal(t, map[string]bool{"ic-b": true, "ic-c": true}, selected)
	nodes := inv.Snapshot().Nodes
	require.Zero(t, nodes[0].Resources.GPU.Quantity.Allocated.Value())
	require.Equal(t, int64(8), nodes[1].Resources.GPU.Quantity.Allocated.Value())
	require.Equal(t, int64(8), nodes[2].Resources.GPU.Quantity.Allocated.Value())
}

func TestAdjustRejectsUnresolvedTEEPlatformBeforeInventoryMutation(t *testing.T) {
	tests := []struct {
		name     string
		platform ctypes.TEEPlatform
	}{
		{name: "missing", platform: ctypes.TEEPlatformNone},
		{name: "unknown", platform: ctypes.TEEPlatform("future")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := &inventory{}
			before := inv.Dup()
			err := inv.Adjust(nil,
				ctypes.WithTEEType(ctypes.TEETypeCPUGPU),
				ctypes.WithTEEPlatform(tt.platform),
			)
			require.ErrorContains(t, err, "unsupported TEE platform")
			require.Equal(t, before, inv.Dup())
		})
	}
}

func TestWildcardGPUOfferReplaysOnUnchangedNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		models []string
		fits   bool
	}{
		{name: "mixed pair", models: []string{"t4", "a100"}},
		{name: "matching pair", models: []string{"a100", "a100"}, fits: true},
		{name: "non-adjacent pair", models: []string{"a100", "t4", "a100"}, fits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := interconnectGroupCluster(1)
			res := multipleReplicasGenReservations(500, 2, 1)
			res.resources.Resources[0].GPU.Attributes[0].Key = "vendor/nvidia/model/*"
			gpu := &cluster.Nodes[0].Resources.GPU
			total := int64(len(tc.models))
			gpu.Quantity = inventoryV1.NewResourcePair(total, total, 0, resource.DecimalSI)
			gpu.Info = nil
			for _, model := range tc.models {
				gpu.Info = append(gpu.Info, inventoryV1.GPUInfo{
					Vendor: "nvidia",
					Name:   model,
				})
			}

			inv := newInventory(cluster)
			before := inv.Snapshot()
			err := inv.Adjust(res)
			if !tc.fits {
				require.ErrorIs(t, err, ctypes.ErrInsufficientCapacity)
				require.Equal(t, before, inv.Snapshot())
				require.Nil(t, res.GetAllocatedResources())
				require.Nil(t, res.ClusterParams())
				return
			}
			require.NoError(t, err)
			require.Equal(t, "vendor/nvidia/model/a100", res.GetAllocatedResources()[0].GPU.Attributes[0].Key)
			replay := newInventory(cluster)
			require.NoError(t, replay.Adjust(res, ctypes.WithReservationReplay(ctypes.TEETypeNone)))
			require.Equal(t, inv.Snapshot(), replay.Snapshot())
		})
	}
}

func TestWildcardGPUSkipsNodeShortOnMemory(t *testing.T) {
	cluster := interconnectGroupCluster(2)
	first := &cluster.Nodes[0].Resources
	for i := range first.GPU.Info {
		first.GPU.Info[i].Name = "t4"
	}
	first.Memory.Quantity.Allocated.Set(first.Memory.Quantity.Allocatable.Value())
	res := multipleReplicasGenReservations(500, 1, 1)
	res.resources.Resources[0].GPU.Attributes[0].Key = "vendor/nvidia/model/*"

	require.NoError(t, newInventory(cluster).Adjust(res))
}
