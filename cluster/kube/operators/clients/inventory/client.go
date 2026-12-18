package inventory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"pkg.akt.dev/go/util/ctxlog"

	inventoryV1 "pkg.akt.dev/go/inventory/v1"

	kutil "github.com/akash-network/provider/cluster/kube/util"
	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	cinventory "github.com/akash-network/provider/cluster/types/v1beta3/clients/inventory"
	"github.com/akash-network/provider/tools/fromctx"
)

type inventoryEvent int

const (
	inventoryEventUpdated inventoryEvent = iota
	inventoryEventDeleted
)

const (
	runtimeClassNvidia = "nvidia"
)

type client struct {
	ctx   context.Context
	group *errgroup.Group
	subch chan chan<- ctypes.Inventory
}

type inventory struct {
	inventoryV1.Cluster
	// sanitized keeps the non-negative view used for bids, snapshots, and metrics.
	sanitized inventoryV1.Cluster
}

type inventoryState struct {
	evt     inventoryEvent
	cluster *inventoryV1.Cluster
}

var (
	_ cinventory.Client = (*client)(nil)
)

func NewClient(ctx context.Context) (cinventory.Client, error) {
	group, ctx := errgroup.WithContext(ctx)

	cl := &client{
		ctx:   ctx,
		subch: make(chan chan<- ctypes.Inventory, 1),
		group: group,
	}

	group.Go(cl.discovery)

	return cl, nil
}

func (cl *client) ResultChan() <-chan ctypes.Inventory {
	ch := make(chan ctypes.Inventory, 1)

	select {
	case <-cl.ctx.Done():
		close(ch)
	case cl.subch <- ch:
	}

	return ch
}

func (cl *client) discovery() error {
	var ictx context.Context
	icancel := func() {}

	defer func() {
		icancel()
	}()

	kc := fromctx.MustKubeClientFromCtx(cl.ctx)
	log := ctxlog.LogcFromCtx(cl.ctx).With("module", "operator-inventory-client")

	const namespace = "akash-services"

	svcOpts := metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/name=inventory" +
			",app.kubernetes.io/instance=inventory-service" +
			",app.kubernetes.io/component=operator" +
			",app.kubernetes.io/part-of=provider",
	}

	watcher, err := kc.CoreV1().Services(namespace).Watch(cl.ctx, svcOpts)
	if err != nil {
		return err
	}

	defer func() {
		watcher.Stop()
	}()

	svcEvents := watcher.ResultChan()
	inv := inventoryV1.Cluster{}

	var invch chan inventoryState

	var ctrlexitch <-chan struct{}
	var subs []chan<- inventoryV1.Cluster

	isConnected := false

	var svc *corev1.Service

	const reconnect = 5 * time.Second
	const rewatch = time.Second

	reconnecttm := time.NewTimer(reconnect)
	reconnecttm.Stop()

	publish := func() {
		for _, ch := range subs {
			ch <- *inv.Dup()
		}
	}

	startConnector := func() {
		if svc == nil {
			return
		}

		icancel()
		reconnecttm.Stop()

		select {
		case <-ctrlexitch:
		default:
		}

		ctrlexitch = nil

		// a channel per connector, so nothing a replaced one sends is read
		invch = make(chan inventoryState, 1)

		if isConnected {
			inv = inventoryV1.Cluster{}
			publish()
		}

		isConnected = false
		ictx, icancel = context.WithCancel(cl.ctx)
		ctrlexitch, err = newInventoryConnector(ictx, svc, invch)
		if err != nil {
			reconnecttm.Reset(reconnect)
		}
	}

	dropService := func() {
		svc = nil
		icancel()
		invch = nil
		ctrlexitch = nil
		reconnecttm.Stop()
		inv = inventoryV1.Cluster{}
		publish()
	}

	setService := func(curr *corev1.Service) {
		if svc == nil || svc.UID != curr.UID || !reflect.DeepEqual(svc.Spec.Ports, curr.Spec.Ports) {
			svc = curr
			startConnector()
		}
	}

	type svcWatch struct {
		list    *corev1.ServiceList
		watcher watch.Interface
	}

	var rewatchch <-chan time.Time

	watchch := make(chan svcWatch, 2)

	// off the loop, so a slow api server does not hold up inventory updates
	restartWatch := func() {
		rewatchch = nil

		go func() {
			var res svcWatch

			defer func() {
				watchch <- res
			}()

			lctx, lcancel := context.WithTimeout(cl.ctx, 30*time.Second)
			list, lerr := kc.CoreV1().Services(namespace).List(lctx, svcOpts)
			lcancel()
			if lerr != nil {
				log.Error("couldn't list inventory service", "err", lerr)
				return
			}

			watchch <- svcWatch{list: list}

			opts := svcOpts
			opts.ResourceVersion = list.ResourceVersion

			w, werr := kc.CoreV1().Services(namespace).Watch(cl.ctx, opts)
			if werr != nil {
				log.Error("couldn't restart watcher on inventory service", "err", werr)
				return
			}

			res.watcher = w
		}()
	}

	reconcile := func(list *corev1.ServiceList) {
		var curr *corev1.Service
		for i := range list.Items {
			if curr == nil || (svc != nil && list.Items[i].UID == svc.UID) {
				curr = &list.Items[i]
			}
		}

		switch {
		case curr != nil:
			setService(curr)
		case svc != nil:
			dropService()
		}
	}

	for {
		select {
		case <-cl.ctx.Done():
			return cl.ctx.Err()
		case <-rewatchch:
			restartWatch()
		case res := <-watchch:
			if res.list != nil {
				reconcile(res.list)

				continue
			}

			if res.watcher == nil {
				rewatchch = time.After(reconnect)

				continue
			}

			watcher = res.watcher
			svcEvents = watcher.ResultChan()
		case <-ctrlexitch:
			reconnecttm.Reset(reconnect)
			// startConnector()
		case <-reconnecttm.C:
			startConnector()
		case evt, isopen := <-svcEvents:
			if !isopen {
				watcher.Stop()
				svcEvents = nil
				rewatchch = time.After(rewatch)

				continue
			}

			switch obj := evt.Object.(type) {
			case *corev1.Service:
				switch evt.Type {
				case watch.Added, watch.Modified:
					setService(obj)
				case watch.Deleted:
					if svc != nil && svc.UID == obj.UID {
						dropService()
					}
				}
			}
		case state := <-invch:
			if !isConnected {
				isConnected = true
			}

			switch state.evt {
			case inventoryEventUpdated:
				inv = *state.cluster
			case inventoryEventDeleted:
				inv = inventoryV1.Cluster{}
			}

			publish()
		case reqch := <-cl.subch:
			ch := make(chan inventoryV1.Cluster, 1)

			subs = append(subs, ch)

			cl.group.Go(func() error {
				return cl.subscriber(ch, reqch)
			})

			if isConnected {
				ch <- *inv.Dup()
			}
		}
	}
}

func (cl *client) subscriber(in <-chan inventoryV1.Cluster, out chan<- ctypes.Inventory) error {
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

func newInventoryConnector(ctx context.Context, svc *corev1.Service, invch chan<- inventoryState) (<-chan struct{}, error) {
	ctx, cancel := context.WithCancel(ctx)
	group, ctx := errgroup.WithContext(ctx)

	var svcPort int32

	for _, sport := range svc.Spec.Ports {
		if sport.Name == "grpc" {
			svcPort = sport.Port
			break
		}
	}

	endpoint := fmt.Sprintf("%s.%s.svc.cluster.local:%d", svc.Name, svc.Namespace, svcPort)

	sigdone := make(chan struct{}, 1)

	isUnderTest := fromctx.IsInventoryUnderTestFromCtx(ctx)

	var pf *portforward.PortForwarder

	if !kutil.IsInsideKubernetes() || isUnderTest {
		kc := fromctx.MustKubeClientFromCtx(ctx)

		pods, err := kc.CoreV1().Pods(svc.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "app.kubernetes.io/name=inventory" +
				",app.kubernetes.io/instance=inventory-service" +
				",app.kubernetes.io/component=operator" +
				",app.kubernetes.io/part-of=provider",
		})
		if err != nil {
			cancel()
			return nil, err
		}

		if len(pods.Items) == 0 {
			cancel()
			return nil, fmt.Errorf("no inventory pods available") // nolint: err113
		}

		var pod *corev1.Pod

		for i, p := range pods.Items {
			if p.Status.Phase == corev1.PodRunning {
				pod = &pods.Items[i]
				break
			}
		}

		if pod == nil {
			cancel()
			return nil, fmt.Errorf("no inventory pods available") // nolint: err113
		}

	loop:
		for _, container := range pod.Spec.Containers {
			if container.Name == "operator-inventory" {
				for _, port := range container.Ports {
					if port.Name == "grpc" {
						svcPort = port.ContainerPort
						break loop
					}
				}
			}
		}

		var ports []portforward.ForwardedPort
		if !isUnderTest {
			kubecfg := fromctx.MustKubeConfigFromCtx(ctx)
			roundTripper, upgrader, err := spdy.RoundTripperFor(kubecfg)
			if err != nil {
				cancel()
				return nil, err
			}

			hcl := &http.Client{Transport: roundTripper}

			req := kc.Discovery().RESTClient().Post().
				Prefix("/api/v1").
				Resource("pods").
				Namespace(pod.Namespace).
				Name(pod.Name).
				SubResource("portforward")

			dialer := spdy.NewDialer(upgrader, hcl, http.MethodPost, req.URL())

			errch := make(chan error, 1)
			pf, err = portforward.New(dialer, []string{fmt.Sprintf(":%d", svcPort)}, ctx.Done(), make(chan struct{}), nil, nil)
			if err != nil {
				cancel()
				return nil, err
			}

			group.Go(func() error {
				err := pf.ForwardPorts()
				cancel()
				errch <- err
				return err
			})

			group.Go(func() error {
				<-ctx.Done()
				pf.Close()

				return ctx.Err()
			})

			select {
			case <-pf.Ready:
			case err := <-errch:
				return nil, err
			}

			if ports, err = pf.GetPorts(); err != nil {
				return nil, err
			}
		} else {
			ports = append(ports, portforward.ForwardedPort{Local: uint16(svcPort)}) // nolint: gosec
		}

		endpoint = fmt.Sprintf("localhost:%d", ports[0].Local)
	}

	group.Go(func() error {
		return inventoryRun(ctx, endpoint, invch)
	})

	group.Go(func() error {
		<-ctx.Done()
		cancel()

		sigdone <- struct{}{}

		return ctx.Err()
	})

	return sigdone, nil
}

func inventoryRun(ctx context.Context, endpoint string, invch chan<- inventoryState) error {
	log := ctxlog.LogcFromCtx(ctx).With("module", "operator-inventory-client")

	// Establish the gRPC connection
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}

	defer func() {
		log.Debug("inventory runner stopped")

		_ = conn.Close()

		select {
		case invch <- inventoryState{
			evt: inventoryEventDeleted,
		}:
		default:
		}

	}()

	log.Debug("dialing inventory operator", "endpoint", endpoint)

	client := inventoryV1.NewClusterRPCClient(conn)

	var stream inventoryV1.ClusterRPC_StreamClusterClient

	for {
		for stream == nil {
			if state := conn.GetState(); state != connectivity.Ready {
				if !conn.WaitForStateChange(ctx, connectivity.Ready) {
					return ctx.Err()
				}
			}

			// do not replace empty argument with nil. stream will panic
			stream, err = client.StreamCluster(ctx, &emptypb.Empty{})
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return err
				}

				tctx, tcancel := context.WithTimeout(ctx, 2*time.Second)
				<-tctx.Done()
				tcancel()

				if !errors.Is(tctx.Err(), context.DeadlineExceeded) {
					return err
				}
			}
		}

		cluster, err := stream.Recv()
		if err == nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case invch <- inventoryState{
				evt:     inventoryEventUpdated,
				cluster: cluster,
			}:
			}

			continue
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case invch <- inventoryState{
			evt: inventoryEventDeleted,
		}:
		}

		stream = nil

		if errors.Is(err, context.Canceled) {
			return err
		}

		conn.ResetConnectBackoff()
	}
}
