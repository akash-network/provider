package inventory

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/akash-network/provider/tools/fromctx"
)

func TestDiscoveryRestartsClosedServiceWatch(t *testing.T) {
	kc := kfake.NewClientset()

	watchers := make(chan *watch.FakeWatcher, 16)
	kc.PrependWatchReactor("services", func(ktesting.Action) (bool, watch.Interface, error) {
		w := watch.NewFake()
		watchers <- w
		return true, w, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ctx = context.WithValue(ctx, fromctx.CtxKeyKubeClientSet, kubernetes.Interface(kc))

	_, err := NewClient(ctx)
	require.NoError(t, err)

	next := func() *watch.FakeWatcher {
		t.Helper()
		select {
		case w := <-watchers:
			return w
		case <-time.After(5 * time.Second):
			require.FailNow(t, "service watch was not started")
			return nil
		}
	}

	next().Stop()
	next()

	require.Never(t, func() bool { return len(watchers) > 0 }, 100*time.Millisecond, 10*time.Millisecond)
}

func TestDiscoveryRetriesServiceWatchThatCannotRestart(t *testing.T) {
	kc := kfake.NewClientset()

	watchers := make(chan *watch.FakeWatcher, 16)
	calls := 0
	kc.PrependWatchReactor("services", func(ktesting.Action) (bool, watch.Interface, error) {
		calls++
		if calls == 2 {
			return true, nil, errors.New("watch failed")
		}

		w := watch.NewFake()
		watchers <- w
		return true, w, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ctx = context.WithValue(ctx, fromctx.CtxKeyKubeClientSet, kubernetes.Interface(kc))

	_, err := NewClient(ctx)
	require.NoError(t, err)

	(<-watchers).Stop()

	select {
	case <-watchers:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "service watch was not retried")
	}
}

func TestDiscoveryReconcilesServiceAfterWatchRestart(t *testing.T) {
	const namespace = "akash-services"

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "operator-inventory", Namespace: namespace, UID: "svc", Labels: testOperatorLabels},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "grpc", Port: 8080}}},
	}

	kc := kfake.NewClientset(svc)

	watchers := make(chan *watch.FakeWatcher, 16)
	kc.PrependWatchReactor("services", func(ktesting.Action) (bool, watch.Interface, error) {
		w := watch.NewFake()
		watchers <- w
		return true, w, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ctx = context.WithValue(ctx, fromctx.CtxKeyKubeClientSet, kubernetes.Interface(kc))
	ctx = context.WithValue(ctx, fromctx.CtxKeyInventoryUnderTest, true)

	_, err := NewClient(ctx)
	require.NoError(t, err)

	// the connector looks up the operator pod each time it is started
	connects := func() int {
		count := 0
		for _, action := range kc.Actions() {
			if action.Matches("list", "pods") {
				count++
			}
		}
		return count
	}

	connected := func(want int) {
		t.Helper()
		require.Eventually(t, func() bool { return connects() == want }, 2*time.Second, 10*time.Millisecond)
	}

	w := <-watchers
	w.Add(svc)
	connected(1)

	w.Stop()
	w = <-watchers
	require.Never(t, func() bool { return connects() > 1 }, 300*time.Millisecond, 10*time.Millisecond)

	updated := svc.DeepCopy()
	updated.Spec.Ports[0].Port = 9090
	_, err = kc.CoreV1().Services(namespace).Update(ctx, updated, metav1.UpdateOptions{})
	require.NoError(t, err)

	w.Stop()
	<-watchers
	connected(2)
}

func TestDiscoveryPublishesEmptyInventoryWhenServiceIsDeleted(t *testing.T) {
	scaffold := makeInventoryScaffold(t)

	w := watch.NewFake()
	scaffold.kc.PrependWatchReactor("services", ktesting.DefaultWatchReactor(w, nil))

	cl, err := NewClient(scaffold.ctx)
	require.NoError(t, err)

	svc, err := scaffold.kc.CoreV1().Services("akash-services").Get(scaffold.ctx, "operator-inventory", metav1.GetOptions{})
	require.NoError(t, err)

	invch := cl.ResultChan()

	w.Add(svc)
	scaffold.gInv.invch <- makeBaseCluster()

	inv := waitForInventory(t, invch)
	require.NotNil(t, inv)
	require.Len(t, inv.Metrics().Nodes, 1)

	other := svc.DeepCopy()
	other.UID = "other"
	w.Delete(other)
	scaffold.gInv.invch <- makeBaseCluster()

	inv = waitForInventory(t, invch)
	require.NotNil(t, inv)
	require.Len(t, inv.Metrics().Nodes, 1)

	w.Delete(svc)

	inv = waitForInventory(t, invch)
	require.NotNil(t, inv)
	require.Empty(t, inv.Metrics().Nodes)
}

func TestDiscoveryPublishesEmptyInventoryWhenConnectorIsReplaced(t *testing.T) {
	scaffold := makeInventoryScaffold(t)

	w := watch.NewFake()
	scaffold.kc.PrependWatchReactor("services", ktesting.DefaultWatchReactor(w, nil))

	cl, err := NewClient(scaffold.ctx)
	require.NoError(t, err)

	svc, err := scaffold.kc.CoreV1().Services("akash-services").Get(scaffold.ctx, "operator-inventory", metav1.GetOptions{})
	require.NoError(t, err)

	invch := cl.ResultChan()

	w.Add(svc)
	scaffold.gInv.invch <- makeBaseCluster()

	inv := waitForInventory(t, invch)
	require.NotNil(t, inv)
	require.Len(t, inv.Metrics().Nodes, 1)

	svc = svc.DeepCopy()
	svc.Spec.Ports[0].Port++
	w.Modify(svc)

	inv = waitForInventory(t, invch)
	require.NotNil(t, inv)
	require.Empty(t, inv.Metrics().Nodes)
}

func TestDiscoveryAppliesServiceListWhileWatchIsPending(t *testing.T) {
	scaffold := makeInventoryScaffold(t)

	w := watch.NewFake()

	pending := make(chan struct{})
	t.Cleanup(func() { close(pending) })

	var fail atomic.Bool
	scaffold.kc.PrependWatchReactor("services", func(ktesting.Action) (bool, watch.Interface, error) {
		if fail.Load() {
			<-pending
			return true, nil, errors.New("watch failed")
		}

		return true, w, nil
	})

	cl, err := NewClient(scaffold.ctx)
	require.NoError(t, err)

	svc, err := scaffold.kc.CoreV1().Services("akash-services").Get(scaffold.ctx, "operator-inventory", metav1.GetOptions{})
	require.NoError(t, err)

	invch := cl.ResultChan()

	w.Add(svc)
	scaffold.gInv.invch <- makeBaseCluster()

	inv := waitForInventory(t, invch)
	require.NotNil(t, inv)
	require.Len(t, inv.Metrics().Nodes, 1)

	fail.Store(true)
	require.NoError(t, scaffold.kc.CoreV1().Services("akash-services").Delete(scaffold.ctx, svc.Name, metav1.DeleteOptions{}))
	w.Stop()

	inv = waitForInventory(t, invch)
	require.NotNil(t, inv)
	require.Empty(t, inv.Metrics().Nodes)
}
