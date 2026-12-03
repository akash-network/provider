package kube

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	manifest "pkg.akt.dev/go/manifest/v2beta3"
	"pkg.akt.dev/go/testutil"

	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	crd "github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
	akashfake "github.com/akash-network/provider/pkg/client/clientset/versioned/fake"
	"github.com/akash-network/provider/tools/logging/logtest"
)

func TestMigrationWritesRequireAuthorizedSource(t *testing.T) {
	for _, kind := range []string{"hostname", "ip"} {
		for _, state := range []string{"unchanged", "moved", "missing", "invalid", "conflict"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				source := testutil.LeaseID(t)
				destination := source
				destination.DSeq++
				current := source
				if state == "moved" {
					current.DSeq += 2
				}
				if state == "invalid" {
					current.Owner = "invalid"
				}
				metadata := metav1.ObjectMeta{
					Namespace:       hostnameTestNamespace,
					ResourceVersion: "7",
				}
				var obj runtime.Object
				resource := "providerhosts"
				name := "app.example.com"
				if kind == "hostname" {
					metadata.Name = name
					obj = &crd.ProviderHost{
						ObjectMeta: metadata,
						Spec: crd.ProviderHostSpec{
							Owner:        current.Owner,
							Provider:     current.Provider,
							Dseq:         current.DSeq,
							Gseq:         current.GSeq,
							Oseq:         current.OSeq,
							Hostname:     name,
							ServiceName:  "web",
							ExternalPort: 80,
						},
					}
				} else {
					resource = "providerleasedips"
					name = "sharing-key-tcp-80"
					metadata.Name = name
					obj = &crd.ProviderLeasedIP{
						ObjectMeta: metadata,
						Spec: crd.ProviderLeasedIPSpec{
							LeaseID:      crd.LeaseIDFromAkash(current),
							ServiceName:  "web",
							ExternalPort: 80,
							Port:         80,
							SharingKey:   "sharing-key",
							Protocol:     "TCP",
						},
					}
				}
				ac := akashfake.NewSimpleClientset()
				if state != "missing" {
					require.NoError(t, ac.Tracker().Add(obj))
				}
				updates := 0
				ac.PrependReactor("update", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					updates++
					update := action.(k8stesting.UpdateAction).GetObject().(metav1.Object)
					require.Equal(t, "7", update.GetResourceVersion())
					if state == "conflict" {
						// Model the API rejecting an intervening write; the client must
						// propagate this conflict instead of rereading and overwriting.
						return true, nil, kerrors.NewConflict(schema.GroupResource{Resource: resource}, name, errors.New("resource version changed"))
					}
					return false, nil, nil
				})
				c := &client{
					ac:  ac,
					ns:  hostnameTestNamespace,
					log: logtest.New(),
				}
				var err error
				if kind == "hostname" {
					err = c.DeclareHostname(ctx, destination, name, "web", 80, &source)
				} else {
					err = c.DeclareIP(ctx, destination, "web", 80, 80, manifest.TCP, "sharing-key", true, &source)
				}
				switch state {
				case "unchanged":
					require.NoError(t, err)
					require.Equal(t, 1, updates)
					if kind == "hostname" {
						stored, err := ac.AkashV2beta2().ProviderHosts(c.ns).Get(ctx, name, metav1.GetOptions{})
						require.NoError(t, err)
						id, err := stored.Spec.LeaseID()
						require.NoError(t, err)
						require.Equal(t, destination, id)
					} else {
						stored, err := ac.AkashV2beta2().ProviderLeasedIPs(c.ns).Get(ctx, name, metav1.GetOptions{})
						require.NoError(t, err)
						require.Equal(t, crd.LeaseIDFromAkash(destination), stored.Spec.LeaseID)
					}
				case "conflict":
					require.True(t, kerrors.IsConflict(err), "%v", err)
					require.Equal(t, 1, updates, "must not retry with a newly read source")
				default:
					require.ErrorIs(t, err, ctypes.ErrMigrationSourceChanged)
					require.Zero(t, updates)
					for _, action := range ac.Actions() {
						require.NotEqual(t, "create", action.GetVerb(), "must not recreate a missing source")
					}
				}
			})
		}
	}
}
