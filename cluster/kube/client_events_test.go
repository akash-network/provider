package kube

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"pkg.akt.dev/go/testutil"

	"github.com/akash-network/provider/cluster/kube/builder"
	crd "github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
)

func TestLeaseEventsFiltersByService(t *testing.T) {
	lid := testutil.LeaseID(t)
	ns := builder.LidNS(lid)

	event := func(regarding string) runtime.Object {
		return &eventsv1.Event{
			ObjectMeta: metav1.ObjectMeta{Name: regarding + ".evt", Namespace: ns},
			Regarding:  corev1.ObjectReference{Name: regarding},
		}
	}

	kobjs := []runtime.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		event("web"),
		event("web-7d9f8c6b5-abcde"),
		event("web-api-5c8d7f9b4-xyz12"),
		event("web-api-0"),
		event("db-0"),
	}

	mani := &crd.Manifest{
		ObjectMeta: metav1.ObjectMeta{Name: ns, Namespace: testKubeClientNs},
		Spec: crd.ManifestSpec{Group: crd.ManifestGroup{Services: []crd.ManifestService{
			{Name: "web"}, {Name: "web-api"}, {Name: "db"},
		}}},
	}

	c := clientForTest(t, kobjs, []runtime.Object{mani})

	regarding := func(services string) []string {
		t.Helper()

		feed, err := c.LeaseEvents(context.Background(), lid, services, false)
		require.NoError(t, err)

		var names []string
		for {
			select {
			case evt := <-feed.ResultChan():
				names = append(names, evt.Regarding.Name)
			case <-feed.Done():
				return names
			}
		}
	}

	require.Len(t, regarding(""), 5)
	require.ElementsMatch(t, []string{"web", "web-7d9f8c6b5-abcde"}, regarding("web"))
	require.ElementsMatch(t, []string{"web-api-5c8d7f9b4-xyz12", "web-api-0"}, regarding("web-api"))
	require.ElementsMatch(t, []string{"web", "web-7d9f8c6b5-abcde", "db-0"}, regarding("web, db"))
	require.Empty(t, regarding("nope"))
}
