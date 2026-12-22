package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/boz/go-lifecycle"
	"github.com/desertbit/timer"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	tpubsub "github.com/troian/pubsub"
	"k8s.io/apimachinery/pkg/api/resource"

	"cosmossdk.io/log"

	sdk "github.com/cosmos/cosmos-sdk/types"

	inventoryV1 "pkg.akt.dev/go/inventory/v1"
	dtypes "pkg.akt.dev/go/node/deployment/v1beta4"
	mtypes "pkg.akt.dev/go/node/market/v1"
	atypes "pkg.akt.dev/go/node/types/attributes/v1"
	rtypes "pkg.akt.dev/go/node/types/resources/v1beta4"
	provider "pkg.akt.dev/go/provider/v1"

	sdlutil "pkg.akt.dev/go/sdl/util"
	"pkg.akt.dev/go/util/pubsub"
	"pkg.akt.dev/node/v2/util/runner"

	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	cinventory "github.com/akash-network/provider/cluster/types/v1beta3/clients/inventory"
	cip "github.com/akash-network/provider/cluster/types/v1beta3/clients/ip"
	cfromctx "github.com/akash-network/provider/cluster/types/v1beta3/fromctx"
	"github.com/akash-network/provider/event"
	"github.com/akash-network/provider/operator/waiter"
	crd "github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
	"github.com/akash-network/provider/tools/fromctx"
	ptypes "github.com/akash-network/provider/types"
)

var (
	// errReservationNotFound is the new error with message "not found"
	errReservationNotFound      = errors.New("reservation not found")
	errInventoryNotAvailableYet = errors.New("inventory status not available yet")
	errInventoryReservation     = errors.New("inventory error")
	errTEEPlatformUnresolved    = fmt.Errorf("%w: TEE platform unresolved", errInventoryReservation)
	errNoLeasedIPsAvailable     = fmt.Errorf("%w: no leased IPs available", errInventoryReservation)
	errInsufficientIPs          = fmt.Errorf("%w: insufficient number of IPs", errInventoryReservation)

	inventoryStatusQuantityZero = resource.NewQuantity(0, resource.DecimalSI)
)

var (
	inventoryRequestsCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name:        "provider_inventory_requests",
		Help:        "",
		ConstLabels: nil,
	}, []string{"action", "result"})

	inventoryReservations = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "provider_inventory_reservations_total",
		Help: "",
	}, []string{"classification", "quantity"})

	clusterInventoryAllocatable = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "provider_inventory_allocatable_total",
		Help: "",
	}, []string{"quantity"})

	clusterInventoryAvailable = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "provider_inventory_available_total",
		Help: "",
	}, []string{"quantity"})
)

type invSnapshotResp struct {
	res *provider.Inventory
	err error
}

type inventoryRequest struct {
	order       mtypes.OrderID
	resources   dtypes.ResourceGroup
	teeType     ctypes.TEEType
	teePlatform ctypes.TEEPlatform
	ch          chan<- inventoryResponse
}

type inventoryResponse struct {
	value ctypes.Reservation
	err   error
}

type inventoryService struct {
	config                 Config
	resolveTEEPlatform     func() ctypes.TEEPlatform
	sub                    pubsub.Subscriber
	statusch               chan chan<- inventoryV1.InventoryMetrics
	statusV1ch             chan chan<- invSnapshotResp
	lookupch               chan inventoryRequest
	reservech              chan inventoryRequest
	unreservech            chan inventoryRequest
	reservationCount       int64
	readych                chan struct{}
	log                    log.Logger
	lc                     lifecycle.Lifecycle
	waiter                 waiter.OperatorWaiter
	availableExternalPorts uint

	clients struct {
		ip        cip.Client
		inventory cinventory.Client
	}
}

func newInventoryService(
	ctx context.Context,
	config Config,
	log log.Logger,
	sub pubsub.Subscriber,
	client Client,
	waiter waiter.OperatorWaiter,
	deployments []ctypes.IDeployment,
) (*inventoryService, error) {
	sub, err := sub.Clone()
	if err != nil {
		return nil, err
	}

	is := &inventoryService{
		config:                 config,
		resolveTEEPlatform:     newTEEPlatformResolver(ctx, client, log),
		sub:                    sub,
		statusch:               make(chan chan<- inventoryV1.InventoryMetrics),
		statusV1ch:             make(chan chan<- invSnapshotResp),
		lookupch:               make(chan inventoryRequest),
		reservech:              make(chan inventoryRequest),
		unreservech:            make(chan inventoryRequest),
		readych:                make(chan struct{}),
		log:                    log.With("module", "inventory-service"),
		lc:                     lifecycle.New(),
		availableExternalPorts: config.InventoryExternalPortQuantity,
		waiter:                 waiter,
	}

	is.clients.inventory = cfromctx.ClientInventoryFromContext(ctx)
	is.clients.ip = cfromctx.ClientIPFromContext(ctx)

	reservations := make([]*reservation, 0, len(deployments))
	for _, d := range deployments {
		res := newReservation(d.LeaseID().OrderID(), d.ManifestGroup())
		res.SetClusterParams(d.ClusterParams())
		res.teeType, res.restoreErr = teeTypeFromDeployment(d)
		if res.restoreErr != nil {
			is.log.Error("keeping capacity for lease with invalid TEE settings", "lid", d.LeaseID(), "err", res.restoreErr)
		}

		reservations = append(reservations, res)
	}

	go is.lc.WatchChannel(ctx.Done())
	go is.run(ctx, reservations)

	return is, nil
}

func (is *inventoryService) done() <-chan struct{} {
	return is.lc.Done()
}

func (is *inventoryService) ready() <-chan struct{} {
	return is.readych
}

func (is *inventoryService) lookup(order mtypes.OrderID, resources dtypes.ResourceGroup) (ctypes.Reservation, error) {
	ch := make(chan inventoryResponse, 1)
	req := inventoryRequest{
		order:     order,
		resources: resources,
		ch:        ch,
	}

	select {
	case is.lookupch <- req:
		response := <-ch
		return response.value, response.err
	case <-is.lc.ShuttingDown():
		return nil, ErrNotRunning
	}
}

func (is *inventoryService) reserve(order mtypes.OrderID, resources dtypes.ResourceGroup) (ctypes.Reservation, error) {
	for idx, res := range resources.GetResourceUnits() {
		if res.CPU == nil {
			return nil, fmt.Errorf("%w: CPU resource at idx %d is nil", ErrInvalidResource, idx)
		}
		if res.GPU == nil {
			return nil, fmt.Errorf("%w: GPU resource at idx %d is nil", ErrInvalidResource, idx)
		}
		if res.Memory == nil {
			return nil, fmt.Errorf("%w: Memory resource at idx %d is nil", ErrInvalidResource, idx)
		}
	}

	teeType, err := teeTypeFromResourceGroup(resources)
	if err != nil {
		inventoryRequestsCounter.WithLabelValues("reserve", "invalid-tee-type").Inc()
		return nil, err
	}

	ch := make(chan inventoryResponse, 1)
	req := inventoryRequest{
		order:     order,
		resources: resources,
		teeType:   teeType,
		ch:        ch,
	}

	// Probe in the order's goroutine so a slow Kubernetes list cannot
	// block inventory updates, ordinary bids, or reservation releases.
	if teeType.IsCC() {
		req.teePlatform = is.resolveTEEPlatform()
	}

	select {
	case is.reservech <- req:
		response := <-ch
		if response.err == nil {
			cnt := atomic.AddInt64(&is.reservationCount, 1)
			is.log.Debug("reservation count", "oid", order, "count", cnt)
		}
		return response.value, response.err
	case <-is.lc.ShuttingDown():
		return nil, ErrNotRunning
	}
}

func (is *inventoryService) unreserve(order mtypes.OrderID) error { // nolint: unparam
	ch := make(chan inventoryResponse, 1)
	req := inventoryRequest{
		order: order,
		ch:    ch,
	}

	select {
	case is.unreservech <- req:
		response := <-ch
		if response.err == nil {
			cnt := atomic.AddInt64(&is.reservationCount, -1)
			is.log.Debug("reservation count", "oid", order, "count", cnt)
		}
		return response.err
	case <-is.lc.ShuttingDown():
		return ErrNotRunning
	}
}

func (is *inventoryService) status(ctx context.Context) (inventoryV1.InventoryMetrics, error) {
	ch := make(chan inventoryV1.InventoryMetrics, 1)

	select {
	case <-is.lc.Done():
		return inventoryV1.InventoryMetrics{}, ErrNotRunning
	case <-ctx.Done():
		return inventoryV1.InventoryMetrics{}, ctx.Err()
	case is.statusch <- ch:
	}

	select {
	case <-is.lc.Done():
		return inventoryV1.InventoryMetrics{}, ErrNotRunning
	case <-ctx.Done():
		return inventoryV1.InventoryMetrics{}, ctx.Err()
	case result := <-ch:
		return result, nil
	}
}

func (is *inventoryService) statusV1(ctx context.Context) (*provider.Inventory, error) {
	ch := make(chan invSnapshotResp, 1)

	select {
	case <-is.lc.Done():
		return nil, ErrNotRunning
	case <-ctx.Done():
		return nil, ctx.Err()
	case is.statusV1ch <- ch:
	}

	select {
	case <-is.lc.Done():
		return nil, ErrNotRunning
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-ch:
		return result.res, result.err
	}
}

func (is *inventoryService) resourcesToCommit(rgroup dtypes.ResourceGroup) dtypes.ResourceGroup {
	replacedResources := make(dtypes.ResourceUnits, 0)

	for _, resource := range rgroup.GetResourceUnits() {
		runits := rtypes.Resources{
			ID: resource.ID,
			CPU: &rtypes.CPU{
				Units:      sdlutil.ComputeCommittedResources(is.config.CPUCommitLevel, resource.GetCPU().GetUnits()),
				Attributes: resource.GetCPU().GetAttributes(),
			},
			GPU: &rtypes.GPU{
				Units:      sdlutil.ComputeCommittedResources(is.config.GPUCommitLevel, resource.GetGPU().GetUnits()),
				Attributes: resource.GetGPU().GetAttributes(),
			},
			Memory: &rtypes.Memory{
				Quantity:   sdlutil.ComputeCommittedResources(is.config.MemoryCommitLevel, resource.GetMemory().GetQuantity()),
				Attributes: resource.GetMemory().GetAttributes(),
			},
			Endpoints: resource.GetEndpoints(),
		}

		storage := make(rtypes.Volumes, 0, len(resource.GetStorage()))

		for _, volume := range resource.GetStorage() {
			storage = append(storage, rtypes.Storage{
				Name:       volume.Name,
				Quantity:   sdlutil.ComputeCommittedResources(is.config.StorageCommitLevel, volume.GetQuantity()),
				Attributes: volume.GetAttributes(),
			})
		}

		runits.Storage = storage

		v := dtypes.ResourceUnit{
			Resources: runits,
			Count:     resource.Count,
			Price:     sdk.DecCoin{},
		}

		replacedResources = append(replacedResources, v)
	}

	result := dtypes.GroupSpec{
		Name:         rgroup.GetName(),
		Requirements: placementRequirements(rgroup),
		Resources:    replacedResources,
	}

	return result
}

// placementRequirements extracts the on-chain placement requirements from
// the concrete ResourceGroup shapes the bid path produces. The committed
// copy must carry them (CS-6 / AKT-406): the inventory client's Adjust
// reads the `capabilities/gpu-interconnect/fabric/...` pin off
// reservation.Resources() to gate interconnect node selection — an empty
// Requirements here silently disabled the tenant's fabric pin.
// Restart-recovered reservations are built from the off-chain manifest
// group instead, which carries no requirements; those stay permissive
// (their pods are already placed, only capacity re-accounting happens).
func placementRequirements(rgroup dtypes.ResourceGroup) atypes.PlacementRequirements {
	switch rg := rgroup.(type) {
	case *dtypes.Group:
		return rg.GroupSpec.Requirements
	case dtypes.Group:
		return rg.GroupSpec.Requirements
	case *dtypes.GroupSpec:
		return rg.Requirements
	case dtypes.GroupSpec:
		return rg.Requirements
	default:
		return atypes.PlacementRequirements{}
	}
}

func (is *inventoryService) updateInventoryMetrics(metrics inventoryV1.Metrics) {
	clusterInventoryAllocatable.WithLabelValues("nodes").Set(float64(len(metrics.Nodes)))
	clusterInventoryAllocatable.WithLabelValues("cpu").Set(float64(metrics.TotalAllocatable.CPU) / 1000)
	clusterInventoryAllocatable.WithLabelValues("gpu").Set(float64(metrics.TotalAllocatable.GPU) / 1000)
	clusterInventoryAllocatable.WithLabelValues("memory").Set(float64(metrics.TotalAllocatable.Memory))
	clusterInventoryAllocatable.WithLabelValues("storage-ephemeral").Set(float64(metrics.TotalAllocatable.StorageEphemeral))
	for class, val := range metrics.TotalAllocatable.Storage {
		clusterInventoryAllocatable.WithLabelValues(fmt.Sprintf("storage-%s", class)).Set(float64(val))
	}

	clusterInventoryAllocatable.WithLabelValues("endpoints").Set(float64(is.config.InventoryExternalPortQuantity))

	clusterInventoryAvailable.WithLabelValues("cpu").Set(float64(metrics.TotalAvailable.CPU) / 1000)
	clusterInventoryAvailable.WithLabelValues("memory").Set(float64(metrics.TotalAvailable.Memory))
	clusterInventoryAvailable.WithLabelValues("storage-ephemeral").Set(float64(metrics.TotalAvailable.StorageEphemeral))
	for class, val := range metrics.TotalAvailable.Storage {
		clusterInventoryAvailable.WithLabelValues(fmt.Sprintf("storage-%s", class)).Set(float64(val))
	}

	clusterInventoryAvailable.WithLabelValues("endpoints").Set(float64(is.availableExternalPorts))
}

func updateReservationMetrics(reservations []*reservation) {
	inventoryReservations.WithLabelValues("none", "quantity").Set(float64(len(reservations)))

	activeCPUTotal := 0.0
	activeGPUTotal := 0.0
	activeMemoryTotal := 0.0
	activeStorageEphemeralTotal := 0.0
	activeEndpointsTotal := 0.0

	pendingCPUTotal := 0.0
	pendingGPUTotal := 0.0
	pendingMemoryTotal := 0.0
	pendingStorageEphemeralTotal := 0.0
	pendingEndpointsTotal := 0.0

	allocated := 0.0
	for _, reservation := range reservations {
		cpuTotal := &pendingCPUTotal
		gpuTotal := &pendingGPUTotal
		memoryTotal := &pendingMemoryTotal
		endpointsTotal := &pendingEndpointsTotal

		if reservation.allocated {
			allocated++
			cpuTotal = &activeCPUTotal
			gpuTotal = &activeGPUTotal
			memoryTotal = &activeMemoryTotal
			endpointsTotal = &activeEndpointsTotal
		}
		for _, resource := range reservation.Resources().GetResourceUnits() {
			*cpuTotal += float64(resource.GetCPU().GetUnits().Value() * uint64(resource.Count))
			*gpuTotal += float64(resource.GetGPU().GetUnits().Value() * uint64(resource.Count))
			*memoryTotal += float64(resource.GetMemory().Quantity.Value() * uint64(resource.Count))
			*endpointsTotal += float64(len(resource.GetEndpoints()))
		}
	}

	inventoryReservations.WithLabelValues("none", "allocated").Set(allocated)

	inventoryReservations.WithLabelValues("active", "cpu").Set(activeCPUTotal)
	inventoryReservations.WithLabelValues("active", "gpu").Set(activeGPUTotal)
	inventoryReservations.WithLabelValues("active", "memory").Set(activeMemoryTotal)
	inventoryReservations.WithLabelValues("active", "storage-ephemeral").Set(activeStorageEphemeralTotal)
	inventoryReservations.WithLabelValues("active", "endpoints").Set(activeEndpointsTotal)

	inventoryReservations.WithLabelValues("pending", "cpu").Set(pendingCPUTotal)
	inventoryReservations.WithLabelValues("pending", "gpu").Set(pendingGPUTotal)
	inventoryReservations.WithLabelValues("pending", "memory").Set(pendingMemoryTotal)
	inventoryReservations.WithLabelValues("pending", "storage-ephemeral").Set(pendingStorageEphemeralTotal)
	inventoryReservations.WithLabelValues("pending", "endpoints").Set(pendingEndpointsTotal)
}

type inventoryServiceState struct {
	inventory    ctypes.Inventory
	heldNodes    map[string]bool
	heldStorage  map[string]bool
	ipAddrUsage  cip.AddressUsage
	reservations []*reservation
}

func countReservedIPs(state *inventoryServiceState) uint {
	reserved := uint(0)
	for _, entry := range state.reservations {
		if !entry.ipsConfirmed {
			reserved += entry.endpointQuantity
		}
	}

	return reserved
}

func availableLeasedIPs(total, inUse, reserved uint) uint {
	if inUse >= total {
		return 0
	}

	available := total - inUse
	if reserved >= available {
		return 0
	}

	return available - reserved
}

func leasedIPStatus(state *inventoryServiceState) inventoryV1.ResourcePair {
	reserved := countReservedIPs(state)
	allocated := state.ipAddrUsage.InUse + reserved

	return inventoryV1.NewResourcePair(
		int64(state.ipAddrUsage.Available), // nolint: gosec
		int64(state.ipAddrUsage.Available), // nolint: gosec
		int64(allocated),                   // nolint: gosec
		resource.DecimalSI)
}

// teeTypeFromResourceGroup extracts the TEE type from the placement requirement
// attributes of a resource group (e.g. tee/type=cpu-gpu).
func teeTypeFromResourceGroup(rg dtypes.ResourceGroup) (ctypes.TEEType, error) {
	var teeType ctypes.TEEType
	for _, attr := range placementRequirements(rg).Attributes {
		if attr.Key != "tee/type" {
			continue
		}
		if teeType.IsCC() {
			return ctypes.TEETypeNone, fmt.Errorf("duplicate tee/type placement attribute")
		}
		parsed, err := ctypes.ParseTEEType(attr.Value)
		if err != nil || !parsed.IsCC() {
			return ctypes.TEETypeNone, fmt.Errorf("invalid tee/type placement attribute %q", attr.Value)
		}
		teeType = parsed
	}
	return teeType, nil
}

// The reservation map has one entry per resource ID. Check each stored
// service before trusting that map, since several services can share an ID.
func teeTypeFromDeployment(d ctypes.IDeployment) (ctypes.TEEType, error) {
	if stored, ok := d.(interface{ ServiceSettings() crd.ClusterSettings }); ok {
		return teeTypeFromClusterParams(stored.ServiceSettings())
	}
	return teeTypeFromClusterParams(d.ClusterParams())
}

func teeTypeFromClusterParams(cp interface{}) (ctypes.TEEType, error) {
	var sparams []*crd.SchedulerParams
	switch v := cp.(type) {
	case *crd.ClusterSettings:
		if v == nil {
			return ctypes.TEETypeNone, nil
		}
		sparams = v.SchedulerParams
	case crd.ClusterSettings:
		sparams = v.SchedulerParams
	case crd.ReservationClusterSettings:
		sparams = make([]*crd.SchedulerParams, 0, len(v))
		for _, sp := range v {
			sparams = append(sparams, sp)
		}
	default:
		return ctypes.TEETypeNone, nil
	}

	// All services must agree on the TEE type. Only services with
	// attestation enabled need a sidecar.
	var teeType ctypes.TEEType
	var needsSidecar bool
	for _, sp := range sparams {
		if sp == nil {
			continue
		}
		parsed, err := ctypes.ParseTEEType(sp.TEEType)
		if err != nil {
			return ctypes.TEETypeNone, fmt.Errorf("invalid stored TEE type %q: %w", sp.TEEType, err)
		}
		// Placement alone can select a confidential runtime. When service
		// TEE params are absent, follow the sidecar webhook's runtime check.
		if parsed == ctypes.TEETypeNone {
			if !sp.RuntimeClass.Is(ctypes.WithCC()) {
				continue
			}
			parsed = ctypes.TEETypeCPU
			if sp.RuntimeClass.Is(ctypes.WithGPU()) {
				parsed = ctypes.TEETypeCPUGPU
			}
		}
		if teeType.IsCC() && teeType != parsed {
			return ctypes.TEETypeNone, fmt.Errorf("conflicting stored TEE types %q and %q", teeType, parsed)
		}
		teeType = parsed
		needsSidecar = needsSidecar || !sp.AttestationDisabled
	}
	if !needsSidecar {
		return ctypes.TEETypeNone, nil
	}
	return teeType, nil
}

// A restored lease may never have fit a snapshot in this process. Protect
// nodes with compatible hardware until we can account for its placement.
func holdCompatibleNodes(held map[string]bool, nodes inventoryV1.Nodes, group dtypes.ResourceGroup) {
	for _, res := range group.GetResourceUnits() {
		count := res.GPU.Units.Value()
		attrs, gpuErr := cinventory.ParseGPUAttributes(res.GPU.Attributes)
		for _, node := range nodes {
			if ok, err := cinventory.CPUArchMatches(node.Resources.CPU.Info, res.CPU.Attributes); err == nil && !ok {
				continue
			}
			if count > 0 && gpuErr == nil {
				if _, _, ok := cinventory.MatchGPU(node.Resources.GPU.Info, attrs, count); !ok {
					continue
				}
			}
			held[node.Name] = true
		}
	}
}

func persistentClasses(group dtypes.ResourceGroup) []string {
	var classes []string
	for _, res := range group.GetResourceUnits() {
		for _, volume := range res.Storage {
			if attrs, err := cinventory.ParseStorageAttributes(volume.Attributes); err == nil && attrs.Persistent {
				classes = append(classes, attrs.Class)
			}
		}
	}
	return classes
}

func (is *inventoryService) replayPending(state *inventoryServiceState) {
	state.heldNodes = nil
	state.heldStorage = nil
	var nodes inventoryV1.Nodes
	for _, r := range state.reservations {
		if r.allocated {
			continue
		}
		// Pending sidecars consume capacity even before platform discovery.
		err := r.adjust(state.inventory, nil, ctypes.WithReservationReplay(r.teeType))
		if err == nil {
			continue
		}
		is.log.Error("adjust inventory for pending reservation", "oid", r.OrderID(), "err", err)

		// Adjust is atomic. Keep the last placement off limits to new bids,
		// but let other pending reservations replay against the full cluster.
		if state.heldNodes == nil {
			state.heldNodes = make(map[string]bool)
			state.heldStorage = make(map[string]bool)
		}
		if len(r.placedNodes) > 0 {
			maps.Copy(state.heldNodes, r.placedNodes)
		} else {
			if nodes == nil {
				nodes = state.inventory.Snapshot().Nodes
			}
			holdCompatibleNodes(state.heldNodes, nodes, r.Resources())
		}
		// Persistent pools are shared even if the original node is gone.
		for _, class := range persistentClasses(r.Resources()) {
			state.heldStorage[class] = true
		}
	}
}

func (is *inventoryService) handleRequest(req inventoryRequest, state *inventoryServiceState) {
	log := is.log.With("oid", req.order)

	if len(state.heldStorage) > 0 {
		for _, class := range persistentClasses(req.resources) {
			if state.heldStorage[class] {
				log.Info("pending reservation needs storage class", "class", class)
				inventoryRequestsCounter.WithLabelValues("reserve", "insufficient-capacity").Inc()
				req.ch <- inventoryResponse{err: ctypes.ErrInsufficientCapacity}
				return
			}
		}
	}

	if req.teeType.IsCC() && req.teePlatform == ctypes.TEEPlatformNone {
		log.Info("TEE platform unresolved", "tee_type", req.teeType)
		inventoryRequestsCounter.WithLabelValues("reserve", "unresolved-tee-platform").Inc()
		req.ch <- inventoryResponse{err: errTEEPlatformUnresolved}
		return
	}

	// convert the resources to the committed amount
	resourcesToCommit := is.resourcesToCommit(req.resources)
	// create new registration if capacity available
	reservation := newReservation(req.order, resourcesToCommit)

	{
		jReservation, _ := json.Marshal(req.resources.GetResourceUnits())
		log.Debug("reservation requested", "resources", string(jReservation))
	}

	if reservation.endpointQuantity != 0 {
		if is.clients.ip == nil {
			req.ch <- inventoryResponse{err: errNoLeasedIPsAvailable}
			return
		}
		reserved := countReservedIPs(state)
		available := availableLeasedIPs(state.ipAddrUsage.Available, state.ipAddrUsage.InUse, reserved)
		if reservation.endpointQuantity > available {
			log.Info("insufficient number of IP addresses available")
			req.ch <- inventoryResponse{err: fmt.Errorf("%w: unable to reserve %d", errInsufficientIPs, reservation.endpointQuantity)}
			return
		}

		log.Info("reservation used leased IPs", "used", reservation.endpointQuantity, "available", state.ipAddrUsage.Available, "in_use", state.ipAddrUsage.InUse, "reserved", reserved, "remaining", available)
	} else {
		reservation.ipsConfirmed = true // No IPs, just mark it as confirmed implicitly
	}

	reservation.teeType = req.teeType
	err := reservation.adjust(state.inventory, state.heldNodes, ctypes.WithTEEType(req.teeType), ctypes.WithTEEPlatform(req.teePlatform))
	if err != nil {
		log.Info("insufficient capacity for reservation")
		inventoryRequestsCounter.WithLabelValues("reserve", "insufficient-capacity").Inc()
		req.ch <- inventoryResponse{err: err}
		return
	}

	// Add the reservation to the list
	state.reservations = append(state.reservations, reservation)
	req.ch <- inventoryResponse{value: reservation}
	inventoryRequestsCounter.WithLabelValues("reserve", "create").Inc()
}

// A TEE label change need not produce an inventory update. Let the next TEE
// order retry a miss, limiting bursts to one node list per cooldown.
func newTEEPlatformResolver(ctx context.Context, client Client, log log.Logger) func() ctypes.TEEPlatform {
	const retryDelay = 30 * time.Second
	var mu sync.Mutex
	var platform ctypes.TEEPlatform
	var retryAfter time.Time

	return func() ctypes.TEEPlatform {
		mu.Lock()
		defer mu.Unlock()
		if platform != ctypes.TEEPlatformNone || time.Now().Before(retryAfter) || ctx.Err() != nil {
			return platform
		}

		platform = client.DetectTEEPlatform(ctx)
		if platform == ctypes.TEEPlatformNone {
			retryAfter = time.Now().Add(retryDelay)
		} else {
			log.Info("detected TEE platform", "platform", platform)
		}
		return platform
	}
}

func (is *inventoryService) run(ctx context.Context, reservationsArg []*reservation) {
	defer is.lc.ShutdownCompleted()
	defer is.sub.Close()

	rctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	state := &inventoryServiceState{
		inventory:    nil,
		reservations: reservationsArg,
	}
	is.log.Info("starting with existing reservations", "count", len(state.reservations))

	// wait on the operators to be ready
	err := is.waiter.WaitForAll(ctx)
	if err != nil {
		is.lc.ShutdownInitiated(err)
		return
	}

	var runch <-chan runner.Result
	var currinv ctypes.Inventory

	invupch := make(chan ctypes.Inventory, 1)

	// Rebuild from the unadjusted snapshot unless a newer one is queued.
	refreshPending := func() {
		if currinv != nil {
			select {
			case invupch <- currinv:
			default:
			}
		}
	}

	invch := is.clients.inventory.ResultChan()
	var reservech <-chan inventoryRequest

	setAllocated := func(res *reservation, allocated bool) {
		res.allocated = allocated
		res.deployedAt = time.Time{}
		if allocated {
			is.availableExternalPorts -= reservationCountEndpoints(res)
		} else {
			is.availableExternalPorts += reservationCountEndpoints(res)
		}
		is.log.Debug("reservation status update",
			"oid", res.OrderID(),
			"group_name", res.Resources().GetName(),
			"allocated", allocated)
	}

	// A deployed lease keeps its reservation until a snapshot taken after its
	// pods were scheduled arrives, or the settle period passes without one.
	var settlech <-chan time.Time
	settle := func(age time.Duration) {
		settlech = nil
		wait := time.Duration(0)
		for _, res := range state.reservations {
			if res.deployedAt.IsZero() {
				continue
			}
			left := age - time.Since(res.deployedAt)
			if left <= 0 {
				setAllocated(res, true)
			} else if wait == 0 || left < wait {
				wait = left
			}
		}
		if wait > 0 {
			settlech = time.After(wait)
		}
	}

	resumeProcessingReservations := func() {
		reservech = is.reservech
	}

	t := timer.NewStoppedTimer()

	updateIPs := func() {
		if is.clients.ip != nil {
			reservech = nil
			if runch == nil {
				t.Stop()
				runch = is.runCheck(rctx, state)
			}
		} else if reservech == nil && state.inventory != nil {
			reservech = is.reservech
		}
	}

	bus := fromctx.MustPubSubFromCtx(ctx)

	signalch := make(chan struct{}, 1)
	trySignal := func() {
		select {
		case signalch <- struct{}{}:
		default:
		}
	}
loop:
	for {
		// Apply a queued rebuild before taking a new reservation, which would
		// otherwise be checked against the outdated inventory.
		nextReserve := reservech
		if len(invupch) > 0 {
			nextReserve = nil
		}

		select {
		case err := <-is.lc.ShutdownRequest():
			is.log.Debug("received shutdown request", "err", err)
			is.lc.ShutdownInitiated(err)
			break loop
		case ev := <-is.sub.Events():
			switch ev := ev.(type) { // nolint: gocritic
			case event.ClusterDeployment:
				// mark reservation allocated if deployment successful
				for _, res := range state.reservations {
					if !res.OrderID().Equals(ev.LeaseID.OrderID()) {
						continue
					}
					if res.Resources().GetName() != ev.Group.Name {
						continue
					}

					switch ev.Status {
					case event.ClusterDeploymentDeployed:
						if res.allocated || !res.deployedAt.IsZero() {
							break
						}
						if is.config.InventorySettlePeriod <= 0 {
							setAllocated(res, true)
							refreshPending()
							break
						}
						res.deployedAt = time.Now()
						if settlech == nil {
							settlech = time.After(is.config.InventorySettlePeriod)
						}
					case event.ClusterDeploymentPending:
						res.deployedAt = time.Time{}
						if res.allocated {
							setAllocated(res, false)
							refreshPending()
						}
					}

					break
				}

				updateIPs()
			}
		case <-t.C:
			updateIPs()
		case req := <-nextReserve:
			is.handleRequest(req, state)
		case req := <-is.lookupch:
			// lookup registration
			for _, res := range state.reservations {
				if !res.OrderID().Equals(req.order) {
					continue
				}
				if res.Resources().GetName() != req.resources.GetName() {
					continue
				}
				if res.restoreErr != nil {
					req.ch <- inventoryResponse{err: res.restoreErr}
					inventoryRequestsCounter.WithLabelValues("lookup", "invalid-tee-type").Inc()
					continue loop
				}
				req.ch <- inventoryResponse{value: res}
				inventoryRequestsCounter.WithLabelValues("lookup", "found").Inc()
				continue loop
			}

			inventoryRequestsCounter.WithLabelValues("lookup", "not-found").Inc()
			req.ch <- inventoryResponse{err: errReservationNotFound}
		case req := <-is.unreservech:
			is.log.Debug("unreserving capacity", "oid", req.order)
			// remove reservation

			is.log.Info("attempting to removing reservation", "oid", req.order)

			for idx, res := range state.reservations {
				if !res.OrderID().Equals(req.order) {
					continue
				}

				is.log.Info("removing reservation", "oid", res.OrderID())

				state.reservations = append(state.reservations[:idx], state.reservations[idx+1:]...)
				// Give the capacity back now. The next inventory snapshot can be
				// hours away on a quiet cluster.
				refreshPending()
				// reclaim availableExternalPorts if unreserving allocated resources
				if res.allocated {
					is.availableExternalPorts += reservationCountEndpoints(res)
				}

				req.ch <- inventoryResponse{value: res}
				is.log.Info("unreserve capacity complete", "oid", req.order)
				inventoryRequestsCounter.WithLabelValues("unreserve", "destroyed").Inc()
				continue loop
			}

			inventoryRequestsCounter.WithLabelValues("unreserve", "not-found").Inc()
			req.ch <- inventoryResponse{err: errReservationNotFound}
		case responseCh := <-is.statusch:
			select {
			case responseCh <- is.getStatus(state):
			default:
			}
			inventoryRequestsCounter.WithLabelValues("status", "success").Inc()
		case responseCh := <-is.statusV1ch:
			resp, err := is.getStatusV1(state)
			select {
			case responseCh <- invSnapshotResp{
				res: resp,
				err: err,
			}:
			default:
			}

			if err == nil {
				inventoryRequestsCounter.WithLabelValues("status", "success").Inc()
			} else {
				inventoryRequestsCounter.WithLabelValues("status", "error").Inc()
			}
		case inv, ok := <-invch:
			if !ok {
				is.log.Error("inventory stream closed")
				invch = nil

				continue
			}

			if inv == nil {
				continue
			}

			settle(0)

			select {
			case <-invupch:
			default:
			}

			invupch <- inv
		case <-settlech:
			settle(is.config.InventorySettlePeriod)
			refreshPending()
		case inv := <-invupch:
			currinv = inv.Dup()
			state.inventory = inv

			updateIPs()

			metrics := state.inventory.Metrics()

			is.updateInventoryMetrics(metrics)

			data, err := json.Marshal(&metrics)
			if err == nil {
				is.log.Debug(fmt.Sprintf("cluster resources dump=%s", string(data)))
			} else {
				is.log.Error("unable to dump cluster inventory", "err", err)
			}

			is.replayPending(state)

			trySignal()
		case run := <-runch:
			runch = nil
			t.Reset(5 * time.Second)
			if err := run.Error(); err == nil {
				res := run.Value().(runCheckResult)
				state.ipAddrUsage = res.ipResult

				// Process confirmed IP addresses usage
				for _, confirmedOrderID := range res.confirmedResult {
					for i, entry := range state.reservations {
						if entry.order.Equals(confirmedOrderID) {
							state.reservations[i].ipsConfirmed = true
							is.log.Info("confirmed IP allocation", "oid", confirmedOrderID)
							break
						}
					}
				}
			} else {
				is.log.Error("checking IP addresses", "err", err)
			}

			resumeProcessingReservations()

			trySignal()
		case <-signalch:
			inv, err := is.getStatusV1(state)
			if err != nil {
				continue
			}

			bus.Pub(inv, []string{ptypes.PubSubTopicInventoryStatus}, tpubsub.WithRetain())
		}

		updateReservationMetrics(state.reservations)
	}

	is.log.Debug("shutting down")
	if runch != nil {
		<-runch
	}

	if is.clients.ip != nil {
		is.clients.ip.Stop()
	}

	is.log.Debug("shutdown complete")
}

type confirmationItem struct {
	orderID          mtypes.OrderID
	expectedQuantity uint
}

type runCheckResult struct {
	ipResult        cip.AddressUsage
	confirmedResult []mtypes.OrderID
}

func (is *inventoryService) runCheck(ctx context.Context, state *inventoryServiceState) <-chan runner.Result {
	// Look for unconfirmed IPs, these are IPs that have a deployment created
	// event and are marked allocated. But until the IP address operator has reported
	// that it has actually created the associated resources, we need to consider the total number of end
	// points as pending

	confirm := make([]confirmationItem, 0, len(state.reservations))

	for _, entry := range state.reservations {
		// Skip anything already confirmed or not deployed
		if entry.ipsConfirmed || (!entry.allocated && entry.deployedAt.IsZero()) {
			continue
		}

		confirm = append(confirm, confirmationItem{
			orderID:          entry.OrderID(),
			expectedQuantity: entry.endpointQuantity,
		})
	}

	return runner.Do(func() runner.Result {
		retval := runCheckResult{}
		var err error

		retval.ipResult, err = is.clients.ip.GetIPAddressUsage(ctx)
		if err != nil {
			return runner.NewResult(nil, err)
		}

		for _, confirmItem := range confirm {
			status, err := is.clients.ip.GetIPAddressStatus(ctx, confirmItem.orderID)
			if err != nil {
				// This error is not really fatal, so don't bail on this entirely. The other results
				// retrieved in this code are still valid
				is.log.Error("failed checking IP address usage", "oid", confirmItem.orderID, "err", err)
				continue
			}

			numConfirmed := uint(len(status))
			if numConfirmed == confirmItem.expectedQuantity {
				retval.confirmedResult = append(retval.confirmedResult, confirmItem.orderID)
			}
		}

		return runner.NewResult(retval, nil)
	})
}

func (is *inventoryService) getStatus(state *inventoryServiceState) inventoryV1.InventoryMetrics {
	status := inventoryV1.InventoryMetrics{}

	if state.inventory == nil {
		status.Error = errInventoryNotAvailableYet
		return status
	}

	for _, reservation := range state.reservations {
		total := inventoryV1.MetricTotal{
			Storage: make(map[string]uint64),
		}

		for _, resources := range reservation.Resources().GetResourceUnits() {
			total.AddResources(resources)
		}

		if reservation.allocated {
			status.Active = append(status.Active, total)
		} else {
			status.Pending = append(status.Pending, total)
		}
	}

	status.Available.Nodes = append(status.Available.Nodes, state.inventory.Metrics().Nodes...)

	for class, size := range state.inventory.Metrics().TotalAvailable.Storage {
		status.Available.Storage = append(status.Available.Storage, inventoryV1.StorageStatus{Class: class, Size: int64(size)}) //nolint: gosec
	}

	return status
}

func (is *inventoryService) getStatusV1(state *inventoryServiceState) (*provider.Inventory, error) {
	if state.inventory == nil {
		return nil, errInventoryNotAvailableYet
	}

	cluster := state.inventory.Snapshot()
	sanitizeStatusCluster(&cluster)

	status := &provider.Inventory{
		Cluster:  cluster,
		LeasedIP: leasedIPStatus(state),
		Reservations: provider.Reservations{
			Pending: provider.ReservationsMetric{
				Count:     0,
				Resources: provider.NewResourcesMetric(),
			},
			Active: provider.ReservationsMetric{
				Count:     0,
				Resources: provider.NewResourcesMetric(),
			},
		},
	}

	for _, reservation := range state.reservations {
		runits := reservation.Resources().GetResourceUnits()
		if reservation.allocated {
			status.Reservations.Active.Resources.AddResourceUnits(runits)
			status.Reservations.Active.Count++
		} else {
			status.Reservations.Pending.Resources.AddResourceUnits(runits)
			status.Reservations.Pending.Count++
		}
	}

	return status, nil
}

func sanitizeStatusCluster(cluster *inventoryV1.Cluster) {
	for idx := range cluster.Nodes {
		sanitizeStatusNodeResources(&cluster.Nodes[idx].Resources)
	}

	for idx := range cluster.Storage {
		sanitizeStatusResourcePair(&cluster.Storage[idx].Quantity)
	}
}

func sanitizeStatusNodeResources(resources *inventoryV1.NodeResources) {
	sanitizeStatusResourcePair(&resources.CPU.Quantity)
	sanitizeStatusResourcePair(&resources.Memory.Quantity)
	sanitizeStatusResourcePair(&resources.GPU.Quantity)
	sanitizeStatusResourcePair(&resources.EphemeralStorage)
	sanitizeStatusResourcePair(&resources.VolumesAttached)
	sanitizeStatusResourcePair(&resources.VolumesMounted)
}

func sanitizeStatusResourcePair(pair *inventoryV1.ResourcePair) {
	sanitizeStatusQuantity(pair.Capacity)
	sanitizeStatusQuantity(pair.Allocatable)
	sanitizeStatusQuantity(pair.Allocated)
}

func sanitizeStatusQuantity(quantity *resource.Quantity) {
	if quantity.Cmp(*inventoryStatusQuantityZero) < 0 {
		quantity.Set(0)
	}
}

func reservationCountEndpoints(reservation *reservation) uint {
	var externalPortCount uint

	resources := reservation.Resources().GetResourceUnits()
	// Count the number of endpoints per resource. The number of instances does not affect
	// the number of ports
	for _, resource := range resources {
		for _, endpoint := range resource.Endpoints {
			if endpoint.Kind == rtypes.Endpoint_RANDOM_PORT {
				externalPortCount++
			}
		}
	}

	return externalPortCount
}
