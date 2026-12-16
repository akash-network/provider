package inventory

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/api/resource"
	dvbeta "pkg.akt.dev/go/node/deployment/v1beta4"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
	rtypes "pkg.akt.dev/go/node/types/resources/v1beta4"

	inventoryV1 "pkg.akt.dev/go/inventory/v1"
	"pkg.akt.dev/go/node/types/unit"
	"pkg.akt.dev/go/sdl"

	"github.com/akash-network/provider/cluster/kube/builder"
	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	crd "github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
)

const (
	// 5 CPUs, 5Gi memory for null client.
	nullClientCPU     = 5000
	nullClientGPU     = 2
	nullClientMemory  = 32 * unit.Gi
	nullClientStorage = 512 * unit.Gi
)

type Client interface {
	// ResultChan returns a chan which will receive all the events. If an error occurs
	// or Stop() is called, the implementation will close this channel and
	// release any resources used by the watch.
	ResultChan() <-chan ctypes.Inventory
}

type NullClient interface {
	Client
	Commit(dvbeta.ResourceGroup) bool
}

type commitReq struct {
	res  dvbeta.ResourceGroup
	resp chan<- struct{}
}

type nullInventory struct {
	ctx     context.Context
	group   *errgroup.Group
	subch   chan chan<- ctypes.Inventory
	cmch    chan commitReq
	cluster inventoryV1.Cluster
}

type inventory struct {
	inventoryV1.Cluster
}

var (
	_ Client           = (*nullInventory)(nil)
	_ ctypes.Inventory = (*inventory)(nil)
)

func NewNull(ctx context.Context, nodes ...string) NullClient {
	group, ctx := errgroup.WithContext(ctx)

	cluster := inventoryV1.Cluster{}
	cluster.Storage = append(cluster.Storage, inventoryV1.Storage{
		Quantity: inventoryV1.NewResourcePair(nullClientStorage, nullClientStorage, nullClientStorage-(10*unit.Gi), resource.DecimalSI),
		Info: inventoryV1.StorageInfo{
			Class: "beta2",
		},
	})

	for _, ndName := range nodes {
		nd := inventoryV1.Node{
			Name: ndName,
			Resources: inventoryV1.NodeResources{
				CPU: inventoryV1.CPU{
					Quantity: inventoryV1.NewResourcePairMilli(nullClientCPU, nullClientCPU, 100, resource.DecimalSI),
				},
				Memory: inventoryV1.Memory{
					Quantity: inventoryV1.NewResourcePair(nullClientMemory, nullClientMemory, 1*unit.Gi, resource.DecimalSI),
				},
				GPU: inventoryV1.GPU{
					Quantity: inventoryV1.NewResourcePair(0, 0, 0, resource.DecimalSI),
				},
				EphemeralStorage: inventoryV1.NewResourcePair(nullClientStorage, nullClientStorage, 10*unit.Gi, resource.DecimalSI),
				VolumesAttached:  inventoryV1.NewResourcePair(0, 0, 0, resource.DecimalSI),
				VolumesMounted:   inventoryV1.NewResourcePair(0, 0, 0, resource.DecimalSI),
			},
			Capabilities: inventoryV1.NodeCapabilities{},
		}

		cluster.Nodes = append(cluster.Nodes, nd)
	}

	if len(cluster.Nodes) == 0 {
		cluster.Nodes = append(cluster.Nodes, inventoryV1.Node{
			Name: "solo",
			Resources: inventoryV1.NodeResources{
				CPU: inventoryV1.CPU{
					Quantity: inventoryV1.NewResourcePairMilli(nullClientCPU, nullClientCPU, 100, resource.DecimalSI),
				},
				Memory: inventoryV1.Memory{
					Quantity: inventoryV1.NewResourcePair(nullClientMemory, nullClientMemory, 1*unit.Gi, resource.DecimalSI),
				},
				GPU: inventoryV1.GPU{
					Quantity: inventoryV1.NewResourcePair(nullClientGPU, nullClientGPU, 1, resource.DecimalSI),
				},
				EphemeralStorage: inventoryV1.NewResourcePair(nullClientStorage, nullClientStorage, 10*unit.Gi, resource.DecimalSI),
				VolumesAttached:  inventoryV1.NewResourcePair(0, 0, 0, resource.DecimalSI),
				VolumesMounted:   inventoryV1.NewResourcePair(0, 0, 0, resource.DecimalSI),
			},
			Capabilities: inventoryV1.NodeCapabilities{},
		})
	}

	cl := &nullInventory{
		ctx:     ctx,
		group:   group,
		subch:   make(chan chan<- ctypes.Inventory, 1),
		cmch:    make(chan commitReq, 1),
		cluster: cluster,
	}

	group.Go(cl.run)

	return cl
}

// Commit at the moment commit works on single node clusters
func (cl *nullInventory) Commit(res dvbeta.ResourceGroup) bool {
	ch := make(chan struct{}, 1)

	select {
	case <-cl.ctx.Done():
		return false
	case cl.cmch <- commitReq{
		res:  res,
		resp: ch,
	}:
	}

	select {
	case <-cl.ctx.Done():
		return false
	case <-ch:
		return true
	}
}

func (cl *nullInventory) ResultChan() <-chan ctypes.Inventory {
	ch := make(chan ctypes.Inventory, 1)

	select {
	case <-cl.ctx.Done():
		close(ch)
	case cl.subch <- ch:
	}

	return ch
}

func (cl *nullInventory) run() error {
	var subs []chan<- inventoryV1.Cluster

	for {
		select {
		case <-cl.ctx.Done():
			return cl.ctx.Err()
		case cmreq := <-cl.cmch:
			ru := cmreq.res.GetResourceUnits()

			ndRes := &cl.cluster.Nodes[0].Resources

			for _, res := range ru {
				if res.CPU != nil {
					ndRes.CPU.Quantity.SubNLZ(res.CPU.Units)
				}

				if res.GPU != nil {
					ndRes.GPU.Quantity.SubNLZ(res.GPU.Units)
				}

				if res.Memory != nil {
					ndRes.Memory.Quantity.SubNLZ(res.Memory.Quantity)
				}

				for i, storage := range res.Storage {
					attrs, _ := ParseStorageAttributes(storage.Attributes)

					if !attrs.Persistent {
						if attrs.Class == sdl.StorageClassRAM {
							ndRes.Memory.Quantity.SubNLZ(storage.Quantity)
						} else {
							// ephemeral storage
							tryAdjustEphemeralStorage(&ndRes.EphemeralStorage, &res.Storage[i])
						}
					} else {
						for idx := range cl.cluster.Storage {
							if cl.cluster.Storage[idx].Info.Class == attrs.Class {
								cl.cluster.Storage[idx].Quantity.SubNLZ(storage.Quantity)
								break
							}
						}
					}
				}
			}

			for _, sub := range subs {
				sub <- *cl.cluster.Dup()
			}

			cmreq.resp <- struct{}{}
		case reqch := <-cl.subch:
			ch := make(chan inventoryV1.Cluster, 1)

			subs = append(subs, ch)

			cl.group.Go(func() error {
				return cl.subscriber(ch, reqch)
			})

			ch <- *cl.cluster.Dup()
		}
	}
}

func (cl *nullInventory) subscriber(in <-chan inventoryV1.Cluster, out chan<- ctypes.Inventory) error {
	defer close(out)

	var pending []inventoryV1.Cluster
	var msg ctypes.Inventory
	var och chan<- ctypes.Inventory

	for {
		select {
		case <-cl.ctx.Done():
			return cl.ctx.Err()
		case inv := <-in:
			pending = append(pending, inv)
			if och == nil {
				msg = newInventory(pending[0])
				och = out
			}
		case och <- msg:
			pending = pending[1:]
			if len(pending) > 0 {
				msg = newInventory(pending[0])
			} else {
				och = nil
				msg = nil
			}
		}
	}
}

func newInventory(clState inventoryV1.Cluster) *inventory {
	inv := &inventory{
		Cluster: clState,
	}

	return inv
}

func (inv *inventory) dup() inventory {
	dup := inventory{
		Cluster: *inv.Cluster.Dup(),
	}

	return dup
}

func (inv *inventory) Dup() ctypes.Inventory {
	dup := inv.dup()

	return &dup
}

// tryAdjust cluster inventory
// It returns two boolean values. First indicates if node-wide resources satisfy (true) requirements
// Seconds indicates if cluster-wide resources satisfy (true) requirements
func (inv *inventory) tryAdjust(node int, res *rtypes.Resources, teeType ctypes.TEEType, ccRuntimeClass builder.RuntimeClass) (_ *crd.SchedulerParams, fits bool, _ bool) {
	nd := inv.Nodes[node].Dup()
	sparams := &crd.SchedulerParams{}

	if !tryAdjustCPU(&nd.Resources.CPU, res.CPU) {
		return nil, false, true
	}

	gpuAttrs := res.GPU.Attributes
	defer func() {
		if !fits {
			res.GPU.Attributes = gpuAttrs
		}
	}()
	if !TryAdjustGPU(&nd.Resources.GPU, res.GPU, sparams) {
		return nil, false, true
	}

	if !nd.Resources.Memory.Quantity.SubNLZ(res.Memory.Quantity) {
		return nil, false, true
	}

	storageClasses := inv.Storage.Dup()

	for i, storage := range res.Storage {
		attrs, err := ParseStorageAttributes(storage.Attributes)
		if err != nil {
			return nil, false, false
		}

		if !attrs.Persistent {
			if attrs.Class == sdl.StorageClassRAM {
				if !nd.Resources.Memory.Quantity.SubNLZ(storage.Quantity) {
					return nil, false, true
				}
			} else {
				// ephemeral storage
				if !tryAdjustEphemeralStorage(&nd.Resources.EphemeralStorage, &res.Storage[i]) {
					return nil, false, true
				}
			}

			continue
		}

		if !nd.IsStorageClassSupported(attrs.Class) {
			return nil, false, true
		}

		storageAdjusted := false

		for idx := range storageClasses {
			if storageClasses[idx].Info.Class == attrs.Class {
				if !storageClasses[idx].Quantity.SubNLZ(storage.Quantity) {
					// cluster storage does not have enough space thus break to error
					return nil, false, false
				}
				storageAdjusted = true
				break
			}
		}

		// requested storage class is not present in the cluster
		// there is no point to adjust inventory further
		if !storageAdjusted {
			return nil, false, false
		}
	}

	if teeType.IsCC() {
		sparams.RuntimeClass = ccRuntimeClass

		sidecarCPU := rtypes.NewResourceValue(uint64(builder.SidecarCPULimitMillicores))
		if !nd.Resources.CPU.Quantity.SubMilliNLZ(sidecarCPU) {
			return nil, false, true
		}

		sidecarMemBytes := builder.SidecarMemoryLimitBytes
		if teeType.IsGPU() {
			sidecarMemBytes = builder.SidecarGPUMemoryLimitBytes
		}
		sidecarMem := rtypes.NewResourceValue(uint64(sidecarMemBytes)) //nolint:gosec // sidecarMemBytes is a positive constant
		if !nd.Resources.Memory.Quantity.SubNLZ(sidecarMem) {
			return nil, false, true
		}
	}

	// all requirements for current group have been satisfied
	// commit and move on
	inv.Nodes[node] = nd
	inv.Storage = storageClasses

	if reflect.DeepEqual(sparams, &crd.SchedulerParams{}) {
		return nil, true, true
	}

	return sparams, true, true
}

func tryAdjustCPU(rp *inventoryV1.CPU, res *rtypes.CPU) bool {
	if ok, err := CPUArchMatches(rp.Info, res.Attributes); err != nil || !ok {
		return false
	}

	return rp.Quantity.SubMilliNLZ(res.Units)
}

// MatchGPU finds enough devices for one concrete vendor and model. A wildcard
// allows a choice of models, but the offer can name only one of them.
func MatchGPU(devices inventoryV1.GPUInfoS, attrs GPUAttributes, count uint64) (inventoryV1.GPUInfo, *GPUModelAttributes, bool) {
	type model struct {
		vendor string
		name   string
	}
	matches := make(map[model]uint64)
	for _, info := range devices {
		attr, ok := attrs[info.Vendor].ExistsOrWildcard(info.Name)
		if !ok {
			continue
		}
		if attr != nil {
			if attr.RAM != "" && attr.RAM != info.MemorySize {
				continue
			}
			if attr.Interface != "" && attr.Interface != ctypes.FilterGPUInterface(info.Interface) {
				continue
			}
		}

		key := model{vendor: info.Vendor, name: info.Name}
		matches[key]++
		if matches[key] == count {
			return info, attr, true
		}
	}
	return inventoryV1.GPUInfo{}, nil, false
}

// TryAdjustGPU deducts a replayable GPU allocation and records the chosen
// model, retaining any memory and interface constraints from the order.
func TryAdjustGPU(rp *inventoryV1.GPU, res *rtypes.GPU, sparams *crd.SchedulerParams) bool {
	if res.Units.Value() == 0 {
		return true
	}
	if rp.Quantity.Available().Value() == 0 {
		return false
	}
	attrs, err := ParseGPUAttributes(res.Attributes)
	if err != nil {
		return false
	}
	info, attr, ok := MatchGPU(rp.Info, attrs, res.Units.Value())
	if !ok || !rp.Quantity.SubNLZ(res.Units) {
		return false
	}

	vendor := strings.ToLower(info.Vendor)
	sParamsEnsureGPU(sparams)
	sparams.Resources.GPU.Vendor = vendor
	sparams.Resources.GPU.Model = info.Name

	key := fmt.Sprintf("vendor/%s/model/%s", vendor, info.Name)
	if attr != nil {
		if attr.RAM != "" {
			key = fmt.Sprintf("%s/ram/%s", key, attr.RAM)
		}
		if attr.Interface != "" {
			key = fmt.Sprintf("%s/interface/%s", key, attr.Interface)
		}
	}
	res.Attributes = attrtypes.Attributes{{Key: key, Value: "true"}}
	return true
}

func tryAdjustEphemeralStorage(rp *inventoryV1.ResourcePair, res *rtypes.Storage) bool {
	return rp.SubNLZ(res.Quantity)
}

// nolint: unused
func tryAdjustVolumesAttached(rp *inventoryV1.ResourcePair, res rtypes.ResourceValue) bool {
	return rp.SubNLZ(res)
}

// RuntimeClassForAdjustment resolves a runtime only for new TEE reservations.
// Replay needs a valid TEE type for sidecar sizing, even without a platform.
func RuntimeClassForAdjustment(cfg *ctypes.InventoryOptions) (builder.RuntimeClass, error) {
	if !cfg.TEEType.IsCC() {
		return "", nil
	}
	if cfg.Replay {
		_, err := ctypes.ParseTEEType(string(cfg.TEEType))
		return "", err
	}
	return builder.RuntimeClassForTEEType(cfg.TEEType, cfg.TEEPlatform)
}

// AdjustmentResources keeps the original placement hints separate from the
// mutable resources used for fitting. An outstanding bid has a concrete GPU
// offer. A lease restored from its manifest may have no offer to replay.
func AdjustmentResources(reservation ctypes.ReservationGroup, replay bool) (dvbeta.ResourceUnits, dvbeta.ResourceUnits, error) {
	requested := reservation.Resources().GetResourceUnits()
	selected := requested
	if replay {
		if allocated := reservation.GetAllocatedResources(); len(allocated) != 0 {
			selected = allocated
		}
	}

	if len(selected) != len(requested) {
		return nil, nil, ctypes.ErrGroupResourceMismatch
	}
	adjusted := make(dvbeta.ResourceUnits, len(selected))
	for i, res := range selected {
		if res.ID != requested[i].ID || res.Count != requested[i].Count {
			return nil, nil, ctypes.ErrGroupResourceMismatch
		}
		adjusted[i] = dvbeta.ResourceUnit{
			Resources: res.Resources.Dup(),
			Count:     res.Count,
		}
	}
	return requested, adjusted, nil
}

func (inv *inventory) Adjust(reservation ctypes.ReservationGroup, opts ...ctypes.InventoryOption) error {
	cfg := &ctypes.InventoryOptions{}
	for _, opt := range opts {
		cfg = opt(cfg)
	}

	ccRuntimeClass, err := RuntimeClassForAdjustment(cfg)
	if err != nil {
		return err
	}

	origResources, adjustedResources, err := AdjustmentResources(reservation, cfg.Replay)
	if err != nil {
		return err
	}
	// Only the remaining counts change as replicas are placed.
	resources := slices.Clone(origResources)

	cparams := make(crd.ReservationClusterSettings)

	currInventory := inv.dup()

nodes:
	for nodeIdx := range currInventory.Nodes {
		name := currInventory.Nodes[nodeIdx].Name
		if cfg.ExcludedNodes[name] {
			continue
		}
		for i := len(resources) - 1; i >= 0; i-- {
			adjustedGroup := false

			var adjusted *rtypes.Resources
			if origResources[i].Count == resources[i].Count {
				adjusted = &adjustedResources[i].Resources
			} else {
				adjustedGroup = true
				res := adjustedResources[i].Resources.Dup()
				adjusted = &res
			}

			for ; resources[i].Count > 0; resources[i].Count-- {
				sparams, nStatus, cStatus := currInventory.tryAdjust(nodeIdx, adjusted, cfg.TEEType, ccRuntimeClass)
				if !cStatus {
					// cannot satisfy cluster-wide resources, stop lookup
					break nodes
				}

				if !nStatus {
					// cannot satisfy node-wide resources, try with next node
					continue nodes
				}
				if cfg.SelectedNodes != nil {
					cfg.SelectedNodes[name] = true
				}

				// at this point we expect all replicas of the same service to produce
				// same adjusted resource units as well as cluster params
				if adjustedGroup {
					if !reflect.DeepEqual(adjusted, &adjustedResources[i].Resources) {
						err = ctypes.ErrGroupResourceMismatch
						break nodes
					}

					// all replicas of the same service are expected to have same node selectors and runtimes
					// if they don't match then provider cannot bid
					if !reflect.DeepEqual(sparams, cparams[adjusted.ID]) {
						err = ctypes.ErrGroupResourceMismatch
						break nodes
					}
				} else {
					cparams[adjusted.ID] = sparams
				}
			}

			// all replicas resources are fulfilled when count == 0.
			// remove group from the list to prevent double request of the same resources
			if resources[i].Count == 0 {
				resources = append(resources[:i], resources[i+1:]...)
				goto nodes
			}
		}
	}

	if len(resources) == 0 {
		if !cfg.DryRun {
			*inv = currInventory
		}

		if !cfg.Replay {
			reservation.SetAllocatedResources(adjustedResources)
			reservation.SetClusterParams(cparams)
		}

		return nil
	}

	if err != nil {
		return err
	}

	return ctypes.ErrInsufficientCapacity
}

func (inv *inventory) Snapshot() inventoryV1.Cluster {
	return *inv.Cluster.Dup()
}

func (inv *inventory) Metrics() inventoryV1.Metrics {
	cpuTotal := uint64(0)
	gpuTotal := uint64(0)
	memoryTotal := uint64(0)
	storageEphemeralTotal := uint64(0)
	storageTotal := make(map[string]uint64)

	cpuAvailable := uint64(0)
	gpuAvailable := uint64(0)
	memoryAvailable := uint64(0)
	storageEphemeralAvailable := uint64(0)
	storageAvailable := make(map[string]uint64)

	ret := inventoryV1.Metrics{
		Nodes: make([]inventoryV1.NodeMetrics, 0, len(inv.Nodes)),
	}

	for _, nd := range inv.Nodes {
		invNode := inventoryV1.NodeMetrics{
			Name: nd.Name,
			Allocatable: inventoryV1.ResourcesMetric{
				CPU:              uint64(nd.Resources.CPU.Quantity.Allocatable.MilliValue()), // nolint: gosec
				GPU:              uint64(nd.Resources.GPU.Quantity.Allocatable.Value()),      // nolint: gosec
				Memory:           uint64(nd.Resources.Memory.Quantity.Allocatable.Value()),   // nolint: gosec
				StorageEphemeral: uint64(nd.Resources.EphemeralStorage.Allocatable.Value()),  // nolint: gosec
			},
		}

		cpuTotal += uint64(nd.Resources.CPU.Quantity.Allocatable.MilliValue())             // nolint: gosec
		gpuTotal += uint64(nd.Resources.GPU.Quantity.Allocatable.Value())                  // nolint: gosec
		memoryTotal += uint64(nd.Resources.Memory.Quantity.Allocatable.Value())            // nolint: gosec
		storageEphemeralTotal += uint64(nd.Resources.EphemeralStorage.Allocatable.Value()) // nolint: gosec

		avail := nd.Resources.CPU.Quantity.Available()
		invNode.Available.CPU = uint64(avail.MilliValue()) // nolint: gosec
		cpuAvailable += invNode.Available.CPU

		avail = nd.Resources.GPU.Quantity.Available()
		invNode.Available.GPU = uint64(avail.Value()) // nolint: gosec
		gpuAvailable += invNode.Available.GPU

		avail = nd.Resources.Memory.Quantity.Available()
		invNode.Available.Memory = uint64(avail.Value()) // nolint: gosec
		memoryAvailable += invNode.Available.Memory

		avail = nd.Resources.EphemeralStorage.Available()
		invNode.Available.StorageEphemeral = uint64(avail.Value()) // nolint: gosec
		storageEphemeralAvailable += invNode.Available.StorageEphemeral

		ret.Nodes = append(ret.Nodes, invNode)
	}

	for _, class := range inv.Storage {
		tmp := class.Quantity.Allocatable.DeepCopy()
		storageTotal[class.Info.Class] = uint64(tmp.Value()) //nolint: gosec

		tmp = *class.Quantity.Available()
		storageAvailable[class.Info.Class] = uint64(tmp.Value()) //nolint: gosec
	}

	ret.TotalAllocatable = inventoryV1.MetricTotal{
		CPU:              cpuTotal,
		GPU:              gpuTotal,
		Memory:           memoryTotal,
		StorageEphemeral: storageEphemeralTotal,
		Storage:          storageTotal,
	}

	ret.TotalAvailable = inventoryV1.MetricTotal{
		CPU:              cpuAvailable,
		GPU:              gpuAvailable,
		Memory:           memoryAvailable,
		StorageEphemeral: storageEphemeralAvailable,
		Storage:          storageAvailable,
	}

	return ret
}

func sParamsEnsureGPU(sparams *crd.SchedulerParams) {
	sParamsEnsureResources(sparams)

	if sparams.Resources.GPU == nil {
		sparams.Resources.GPU = &crd.SchedulerResourceGPU{}
	}
}

func sParamsEnsureResources(sparams *crd.SchedulerParams) {
	if sparams.Resources == nil {
		sparams.Resources = &crd.SchedulerResources{}
	}
}
