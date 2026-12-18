package inventory

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"

	inventory "pkg.akt.dev/go/inventory/v1"
	"pkg.akt.dev/go/util/ctxlog"

	"github.com/akash-network/provider/cluster/kube/builder"
	"github.com/akash-network/provider/tools/fromctx"
)

type rancher struct {
	exe    RemotePodCommandExecutor
	ctx    context.Context
	cancel context.CancelFunc
}

type rancherStorage struct {
	isRancher      bool
	isAkashManaged bool
	allocated      resource.Quantity
}

type rancherStorageClasses map[string]*rancherStorage

var rancherWatchRetry = 5 * time.Second

func NewRancher(ctx context.Context) (QuerierStorage, error) {
	kcfg, err := fromctx.KubeConfigFromCtx(ctx)
	if err != nil {
		return nil, err
	}

	kc, err := fromctx.KubeClientFromCtx(ctx)
	if err != nil {
		return nil, err
	}

	group, err := fromctx.ErrGroupFromCtx(ctx)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	r := &rancher{
		exe:    NewRemotePodCommandExecutor(kcfg, kc),
		ctx:    ctx,
		cancel: cancel,
	}

	startch := make(chan struct{}, 1)

	group.Go(func() error {
		return r.run(startch)
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-startch:
	}

	return r, nil
}

func (c *rancher) run(startch chan<- struct{}) error {
	defer func() {
		c.cancel()
	}()

	bus := fromctx.MustPubSubFromCtx(c.ctx)

	var unsubChs []<-chan interface{}

	var pvWatcher watch.Interface
	var pvEvents <-chan watch.Event

	defer func() {
		if pvWatcher != nil {
			pvWatcher.Stop()
		}

		for _, ch := range unsubChs {
			bus.Unsub(ch)
		}
	}()

	events := bus.Sub(topicKubeNS, topicKubeSC, topicKubeNodes)

	log := ctxlog.LogcFromCtx(c.ctx).With("module", "operator-inventory.rancher")
	kc := fromctx.MustKubeClientFromCtx(c.ctx)

	scs := make(rancherStorageClasses)

	allocatable := int64(math.MaxInt64)

	pvMap := make(map[string]corev1.PersistentVolume)

	scrapeCh := make(chan struct{}, 1)
	scrapech := scrapeCh

	startch <- struct{}{}

	tryScrape := func() {
		select {
		case scrapech <- struct{}{}:
		default:
		}
	}

	watchPVs := func() error {
		pvList, err := kc.CoreV1().PersistentVolumes().List(c.ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}

		clear(pvMap)
		for _, params := range scs {
			params.allocated = resource.Quantity{}
		}

		for _, pv := range pvList.Items {
			capacity, exists := pv.Spec.Capacity[corev1.ResourceStorage]
			if !exists {
				continue
			}

			params, exists := scs[pv.Spec.StorageClassName]
			if !exists {
				// counted now, the flags are set when the storage class shows up
				params = &rancherStorage{}
				scs[pv.Spec.StorageClassName] = params
			}

			params.allocated.Add(capacity)

			pvMap[pv.Name] = pv
		}

		watcher, err := kc.CoreV1().PersistentVolumes().Watch(c.ctx, metav1.ListOptions{
			ResourceVersion: pvList.ResourceVersion,
		})
		if err != nil {
			return err
		}

		if pvWatcher != nil {
			pvWatcher.Stop()
		}

		pvWatcher = watcher
		pvEvents = watcher.ResultChan()

		return nil
	}

	var pvRetry <-chan time.Time

	rewatchPVs := func() {
		pvEvents = nil
		pvRetry = nil

		if err := watchPVs(); err != nil {
			log.Error("couldn't start watcher on persistent volumes", "err", err)
			pvRetry = time.After(rancherWatchRetry)
		}

		tryScrape()
	}

	for {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-pvRetry:
			rewatchPVs()
		case evt, isopen := <-pvEvents:
			if !isopen {
				pvEvents = nil
				pvRetry = time.After(time.Second)

				continue
			}

			// nolint: gocritic
			switch obj := evt.Object.(type) {
			case *corev1.PersistentVolume:
				switch evt.Type {
				case watch.Added:
					fallthrough
				case watch.Modified:
					res, exists := obj.Spec.Capacity[corev1.ResourceStorage]
					if !exists {
						break
					}

					params, exists := scs[obj.Spec.StorageClassName]
					if !exists {
						scItem, _ := kc.StorageV1().StorageClasses().Get(c.ctx, obj.Spec.StorageClassName, metav1.GetOptions{})

						lblVal := scItem.Labels[builder.AkashManagedLabelName]
						if lblVal == "" {
							lblVal = falseVal
						}

						params = &rancherStorage{
							isRancher: scItem.Provisioner == "rancher.io/local-path",
						}

						params.isAkashManaged, _ = strconv.ParseBool(lblVal)

						scs[obj.Spec.StorageClassName] = params
					}

					if _, exists = pvMap[obj.Name]; !exists {
						pvMap[obj.Name] = *obj
						params.allocated.Add(res)
					}
				case watch.Deleted:
					res, exists := obj.Spec.Capacity[corev1.ResourceStorage]
					if !exists {
						break
					}

					delete(pvMap, obj.Name)

					params, exists := scs[obj.Spec.StorageClassName]
					if !exists {
						log.Error("persistent volume delete event references untracked storage class", "err", fmt.Errorf("storage class %q is not tracked", obj.Spec.StorageClassName), "driver", "rancher", "storage_class", obj.Spec.StorageClassName, "persistent_volume", obj.Name, "persistent_volume_id", string(obj.UID))
						break
					}

					subStorageAllocatedResource(log, "rancher", obj.Spec.StorageClassName, obj.Name, string(obj.UID), &params.allocated, res, rancherStorageInventoryLogValue(scs))
				}

				tryScrape()
			}
		case rawEvt := <-events:
			switch evt := rawEvt.(type) {
			case watch.Event:
				kind := reflect.TypeOf(evt.Object).String()
				if idx := strings.LastIndex(kind, "."); idx > 0 {
					kind = kind[idx+1:]
				}
				msg := fmt.Sprintf("%8s monitoring %s", evt.Type, kind)

			evtdone:
				switch obj := evt.Object.(type) {
				case *corev1.Node:
					if val, exists := obj.Status.Allocatable[corev1.ResourceEphemeralStorage]; exists {
						allocatable = val.Value()
					}
				case *storagev1.StorageClass:
					switch evt.Type {
					case watch.Added:
						fallthrough
					case watch.Modified:
						lblVal := obj.Labels[builder.AkashManagedLabelName]
						if lblVal == "" {
							lblVal = falseVal
						}

						sc, exists := scs[obj.Name]
						if !exists {
							sc = &rancherStorage{}
						}

						sc.isRancher = obj.Provisioner == "rancher.io/local-path"
						sc.isAkashManaged, _ = strconv.ParseBool(lblVal)
						scs[obj.Name] = sc

						if sc.isRancher && !sc.isAkashManaged {
							log.Info("StorageClass excluded from inventory: label is not set to \"true\"", "storage_class", obj.Name, "label", builder.AkashManagedLabelName)
						}

						scList, _ := kc.StorageV1().StorageClasses().List(c.ctx, metav1.ListOptions{})
						if len(scList.Items) == len(scs) && pvWatcher == nil && pvRetry == nil {
							rewatchPVs()
						}

					case watch.Deleted:
						// volumes can remain without storage class so to keep metrics right when storage class suddenly
						// recreated we don't delete it
					default:
						break evtdone
					}

					log.Info(msg, "name", obj.Name)
				default:
					break evtdone
				}
			}
			tryScrape()
		case <-scrapech:
			var res inventory.ClusterStorage

			for class, params := range scs {
				if params.isRancher && params.isAkashManaged {
					res = append(res, inventory.Storage{
						Quantity: inventory.NewResourcePair(allocatable, allocatable, params.allocated.Value(), resource.DecimalSI),
						Info: inventory.StorageInfo{
							Class: class,
						},
					})
				}
			}

			if len(res) > 0 {
				bus.Pub(storageSignal{
					driver:  "rancher",
					storage: res,
				}, []string{topicInventoryStorage})
			}

			scrapech = scrapeCh
		}
	}
}
