package inventory

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	inventoryV1 "pkg.akt.dev/go/inventory/v1"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
	rtypes "pkg.akt.dev/go/node/types/resources/v1beta4"

	"github.com/akash-network/provider/cluster/kube/builder"
	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
)

func TestReplayReservesTEESidecarMemory(t *testing.T) {
	cluster := archCluster("amd64")
	const memory = builder.SidecarMemoryLimitBytes + 1
	cluster.Nodes[0].Resources.Memory.Quantity = inventoryV1.NewResourcePair(memory, memory, 0, resource.DecimalSI)
	res := archTestOrder("")
	inv := newInventory(cluster)

	// Only the CPU sidecar fits alongside the one-byte workload.
	before := inv.Snapshot()
	err := inv.Adjust(res, ctypes.WithReservationReplay(ctypes.TEETypeCPUGPU))
	require.ErrorIs(t, err, ctypes.ErrInsufficientCapacity)
	require.Equal(t, before, inv.Snapshot())

	require.NoError(t, inv.Adjust(res, ctypes.WithReservationReplay(ctypes.TEETypeCPU)))
	used := inv.Snapshot().Nodes[0].Resources
	require.Equal(t, memory, used.Memory.Quantity.Allocated.Value())
	require.Nil(t, res.GetAllocatedResources())
	require.Nil(t, res.ClusterParams())
}

func TestReplayRejectsUnknownTEEType(t *testing.T) {
	inv := newInventory(archCluster("amd64"))
	before := inv.Snapshot()
	err := inv.Adjust(archTestOrder(""), ctypes.WithReservationReplay("future"))
	require.ErrorContains(t, err, "unknown TEE type")
	require.Equal(t, before, inv.Snapshot())
}

func TestReplayKeepsOfferedGPU(t *testing.T) {
	node := func(model string) inventoryV1.Node {
		n := archCluster("amd64").Nodes[0]
		n.Name = model
		n.Resources.GPU = inventoryV1.GPU{
			Quantity: inventoryV1.NewResourcePair(1, 1, 0, resource.DecimalSI),
			Info:     inventoryV1.GPUInfoS{{Vendor: "nvidia", Name: model}},
		}
		return n
	}
	order := func(model string) *archTestReservation {
		res := archTestOrder("")
		res.group.Resources[0].GPU = &rtypes.GPU{
			Units:      rtypes.NewResourceValue(1),
			Attributes: attrtypes.Attributes{{Key: "vendor/nvidia/model/" + model, Value: "true"}},
		}
		return res
	}
	res := order("*")
	initial := newInventory(inventoryV1.Cluster{Nodes: inventoryV1.Nodes{node("a100")}})
	require.NoError(t, initial.Adjust(res))

	inv := newInventory(inventoryV1.Cluster{Nodes: inventoryV1.Nodes{node("t4"), node("a100")}})
	require.NoError(t, inv.Adjust(res, ctypes.WithReservationReplay(ctypes.TEETypeNone)))
	require.ErrorIs(t, inv.Adjust(order("a100")), ctypes.ErrInsufficientCapacity)
	require.NoError(t, inv.Adjust(order("t4")))
	require.Equal(t, "vendor/nvidia/model/a100", res.GetAllocatedResources()[0].GPU.Attributes[0].Key)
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
