package inventory

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/troian/pubsub"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"

	"github.com/akash-network/provider/cluster/kube/builder"
	"github.com/akash-network/provider/tools/fromctx"
)

func TestRancherRestartsClosedPVWatch(t *testing.T) {
	const class = "local-path"

	pv := func(name, size string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				StorageClassName: class,
				Capacity:         corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
			},
		}
	}

	storageClass := func(name string) *storagev1.StorageClass {
		return &storagev1.StorageClass{
			ObjectMeta:  metav1.ObjectMeta{Name: name, Labels: map[string]string{builder.AkashManagedLabelName: "true"}},
			Provisioner: "rancher.io/local-path",
		}
	}

	sc := storageClass(class)

	// its storage class does not exist yet
	late := pv("pv-late", "4Gi")
	late.Spec.StorageClassName = "late"

	kc := kfake.NewClientset(sc, pv("pv-1", "1Gi"), late)

	watchers := make(chan *watch.FakeWatcher, 16)
	kc.PrependWatchReactor("persistentvolumes", func(ktesting.Action) (bool, watch.Interface, error) {
		w := watch.NewFake()
		watchers <- w
		return true, w, nil
	})

	var failList atomic.Bool
	kc.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
		return failList.CompareAndSwap(true, false), nil, errors.New("api server is away")
	})

	rancherWatchRetry = 50 * time.Millisecond
	t.Cleanup(func() { rancherWatchRetry = 5 * time.Second })

	ctx, cancel := context.WithCancel(context.Background())
	group, ctx := errgroup.WithContext(ctx)
	bus := pubsub.New(ctx, 100)

	ctx = context.WithValue(ctx, fromctx.CtxKeyKubeConfig, &rest.Config{})
	ctx = context.WithValue(ctx, fromctx.CtxKeyKubeClientSet, kubernetes.Interface(kc))
	ctx = context.WithValue(ctx, fromctx.CtxKeyErrGroup, group)
	ctx = context.WithValue(ctx, fromctx.CtxKeyPubSub, bus)

	t.Cleanup(func() {
		cancel()
		_ = group.Wait()
	})

	signals := bus.Sub(topicInventoryStorage)

	_, err := NewRancher(ctx)
	require.NoError(t, err)

	allocated := func(class, want string) {
		t.Helper()
		require.Eventually(t, func() bool {
			select {
			case msg := <-signals:
				for _, storage := range msg.(storageSignal).storage {
					if storage.Info.Class == class {
						return storage.Quantity.Allocated.Cmp(resource.MustParse(want)) == 0
					}
				}
			default:
			}

			return false
		}, 5*time.Second, 10*time.Millisecond)
	}

	next := func() *watch.FakeWatcher {
		t.Helper()
		select {
		case w := <-watchers:
			return w
		case <-time.After(5 * time.Second):
			require.FailNow(t, "persistent volume watch was not started")
			return nil
		}
	}

	bus.Pub(watch.Event{Type: watch.Added, Object: sc}, []string{topicKubeSC})

	first := next()
	allocated(class, "1Gi")

	failList.Store(true)
	first.Stop()

	second := next()
	allocated(class, "1Gi")

	second.Add(pv("pv-2", "2Gi"))
	allocated(class, "3Gi")

	bus.Pub(watch.Event{Type: watch.Added, Object: storageClass("late")}, []string{topicKubeSC})
	allocated("late", "4Gi")

	require.Empty(t, watchers)
}
