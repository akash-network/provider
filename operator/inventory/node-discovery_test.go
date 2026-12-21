package inventory

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	kfake "k8s.io/client-go/kubernetes/fake"
	v1 "pkg.akt.dev/go/inventory/v1"

	"github.com/akash-network/provider/cluster/kube/builder"
	"github.com/akash-network/provider/tools/fromctx"
	"github.com/akash-network/provider/tools/logging/logtest"
)

func TestSubPodAllocatedResourcesLogsAndKeepsNegative(t *testing.T) {
	tests := []struct {
		name            string
		resourceName    corev1.ResourceName
		requestQuantity string
		changeResource  string
		before          string
		subtracted      string
		after           string
		setAllocated    func(*v1.Node)
		allocated       func(*v1.Node) int64
	}{
		{
			name:            "cpu",
			resourceName:    corev1.ResourceCPU,
			requestQuantity: "750m",
			changeResource:  "cpu",
			before:          "500m",
			subtracted:      "750m",
			after:           "-250m",
			setAllocated: func(node *v1.Node) {
				node.Resources.CPU.Quantity.Allocated.SetMilli(500)
			},
			allocated: func(node *v1.Node) int64 {
				return node.Resources.CPU.Quantity.Allocated.MilliValue()
			},
		},
		{
			name:            "gpu",
			resourceName:    builder.ResourceGPUNvidia,
			requestQuantity: "2",
			changeResource:  string(builder.ResourceGPUNvidia),
			before:          "1",
			subtracted:      "2",
			after:           "-1",
			setAllocated: func(node *v1.Node) {
				node.Resources.GPU.Quantity.Allocated.Set(1)
			},
			allocated: func(node *v1.Node) int64 {
				return node.Resources.GPU.Quantity.Allocated.Value()
			},
		},
		{
			name:            "memory",
			resourceName:    corev1.ResourceMemory,
			requestQuantity: "2",
			changeResource:  "memory",
			before:          "1",
			subtracted:      "2",
			after:           "-1",
			setAllocated: func(node *v1.Node) {
				node.Resources.Memory.Quantity.Allocated.Set(1)
			},
			allocated: func(node *v1.Node) int64 {
				return node.Resources.Memory.Quantity.Allocated.Value()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &v1.Node{
				Name: "node1",
				Resources: v1.NodeResources{
					CPU: v1.CPU{
						Quantity: v1.NewResourcePairMilli(1000, 1000, 0, resource.DecimalSI),
					},
					Memory: v1.Memory{
						Quantity: v1.NewResourcePair(1024, 1024, 0, resource.DecimalSI),
					},
					GPU: v1.GPU{
						Quantity: v1.NewResourcePair(4, 4, 0, resource.DecimalSI),
					},
					EphemeralStorage: v1.NewResourcePair(100, 100, 0, resource.DecimalSI),
					VolumesAttached:  v1.NewResourcePair(0, 0, 0, resource.DecimalSI),
					VolumesMounted:   v1.NewResourcePair(0, 0, 0, resource.DecimalSI),
				},
			}
			tt.setAllocated(node)

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "lease-ns",
					Name:      "web-0",
					UID:       k8stypes.UID("pod-uid"),
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "web",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									tt.resourceName: resource.MustParse(tt.requestQuantity),
								},
							},
						},
					},
				},
			}
			log := logtest.New()

			subPodAllocatedResources(log, node, pod)

			require.Negative(t, tt.allocated(node))
			entries := log.Entries()
			require.Len(t, entries, 1)
			require.Equal(t, "error", entries[0].Level)
			require.ErrorIs(t, entries[0].KV["err"].(error), errNegativeAllocatedResource)

			values := entries[0].KV
			require.Equal(t, "node1", values["node"])
			require.Equal(t, "lease-ns/web-0", values["pod"])
			require.Equal(t, "pod-uid", values["pod_id"])

			var before v1.Node
			require.NoError(t, json.Unmarshal([]byte(values["inventory_before"].(string)), &before))
			require.Positive(t, tt.allocated(&before))

			var change allocatedResourceChange
			require.NoError(t, json.Unmarshal([]byte(values["change"].(string)), &change))
			require.Equal(t, "node1", change.Node)
			require.Equal(t, "lease-ns/web-0", change.Pod)
			require.Equal(t, "pod-uid", change.PodID)
			require.Equal(t, tt.changeResource, change.Resource)
			require.Equal(t, tt.before, change.AllocatedBefore)
			require.Equal(t, tt.subtracted, change.Subtracted)
			require.Equal(t, tt.after, change.AllocatedAfter)
		})
	}
}

func readyNode(taints ...corev1.Taint) *corev1.Node {
	return &corev1.Node{
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
		},
		Spec: corev1.NodeSpec{Taints: taints},
	}
}

func TestGenerateLabels_Taints(t *testing.T) {
	tests := []struct {
		name     string
		node     *corev1.Node
		excluded bool
	}{
		{
			name:     "ready, untainted node is included",
			node:     readyNode(),
			excluded: false,
		},
		{
			name:     "NoSchedule taint excludes the node",
			node:     readyNode(corev1.Taint{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}),
			excluded: true,
		},
		{
			name:     "NoExecute taint excludes the node",
			node:     readyNode(corev1.Taint{Key: "CriticalAddonsOnly", Effect: corev1.TaintEffectNoExecute}),
			excluded: true,
		},
		{
			name:     "PreferNoSchedule taint does not exclude the node",
			node:     readyNode(corev1.Taint{Key: "soft", Effect: corev1.TaintEffectPreferNoSchedule}),
			excluded: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			labels, _ := generateLabels(Config{}, tt.node, v1.Node{}, storageClasses{})

			_, managed := labels[builder.AkashManagedLabelName]
			if tt.excluded {
				require.False(t, managed, "tainted node must not be marked akash-managed")
			} else {
				require.True(t, managed, "schedulable node must be marked akash-managed")
			}
		})
	}
}

func TestIsPodAllocatedSkipsFinishedPods(t *testing.T) {
	scheduled := []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}

	tests := map[corev1.PodPhase]bool{
		corev1.PodPending:   true,
		corev1.PodRunning:   true,
		corev1.PodSucceeded: false,
		corev1.PodFailed:    false,
	}
	for phase, want := range tests {
		require.Equal(t, want, isPodAllocated(corev1.PodStatus{Phase: phase, Conditions: scheduled}), phase)
	}

	require.False(t, isPodAllocated(corev1.PodStatus{Phase: corev1.PodPending}))
}

func TestDiscoveryPodReplacesLeftoverPod(t *testing.T) {
	const (
		namespace = "akash-services"
		podName   = "operator-inventory-hardware-discovery-node1"
	)

	kc := kfake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace, UID: "leftover"},
	})

	ctx, cancel := context.WithCancel(context.Background())
	ctx = context.WithValue(ctx, fromctx.CtxKeyKubeClientSet, kubernetes.Interface(kc))

	dp := &nodeDiscovery{
		ctx:       ctx,
		sig:       make(chan string, 1),
		name:      "node1",
		namespace: namespace,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = dp.apiConnector()
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.Eventually(t, func() bool {
		pod, err := kc.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		return err == nil && pod.UID != "leftover"
	}, 5*time.Second, 50*time.Millisecond)
}
