package ip

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"

	manifest "pkg.akt.dev/go/manifest/v2beta3"
	"pkg.akt.dev/go/testutil"

	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	cip "github.com/akash-network/provider/cluster/types/v1beta3/clients/ip"
)

func TestIPOperatorMigrationKeepsOtherProtocol(t *testing.T) {
	runIPOperator(t, false, []runtime.Object{}, nil, func(ctx context.Context, s ipOperatorScaffold) {
		source := testutil.LeaseID(t)
		other := source
		other.DSeq++
		destination := source
		destination.DSeq += 2
		tcp := fakeIPEvent{
			leaseID:      source,
			serviceName:  "tcp",
			port:         80,
			externalPort: 80,
			sharingKey:   "shared",
			protocol:     manifest.TCP,
			eventType:    ctypes.ProviderResourceAdd,
		}
		udp := tcp
		udp.leaseID = other
		udp.serviceName = "udp"
		udp.protocol = manifest.UDP
		s.metalMock.On("CreateIPPassthrough", mock.Anything, buildIPDirective(tcp)).Return(nil).Once()
		s.metalMock.On("CreateIPPassthrough", mock.Anything, buildIPDirective(udp)).Return(nil).Once()
		s.metalMock.On("PurgeIPPassthrough", mock.Anything, mock.Anything).Return(nil)
		require.NoError(t, s.op.applyEvent(ctx, tcp))
		require.NoError(t, s.op.applyEvent(ctx, udp))
		s.metalMock.AssertNotCalled(t, "PurgeIPPassthrough", mock.Anything, mock.Anything)

		migrated := tcp
		migrated.leaseID = destination
		migrated.eventType = ctypes.ProviderResourceUpdate
		s.metalMock.On("CreateIPPassthrough", mock.Anything, buildIPDirective(migrated)).Return(nil).Once()
		require.NoError(t, s.op.applyEvent(ctx, migrated))
		s.metalMock.AssertCalled(t, "PurgeIPPassthrough", mock.Anything, buildIPDirective(tcp))
		s.metalMock.AssertNotCalled(t, "PurgeIPPassthrough", mock.Anything, buildIPDirective(udp))
		require.Len(t, s.op.state, 2)
		for _, entry := range s.op.state {
			if entry.presentProtocol == manifest.UDP {
				require.Equal(t, other, entry.presentLease)
			}
		}

		migrated.eventType = ctypes.ProviderResourceDelete
		require.NoError(t, s.op.applyEvent(ctx, migrated))
		require.Len(t, s.op.state, 1)
		for _, entry := range s.op.state {
			require.Equal(t, manifest.UDP, entry.presentProtocol)
			require.Equal(t, other, entry.presentLease)
		}
		s.metalMock.AssertNotCalled(t, "PurgeIPPassthrough", mock.Anything, cip.ClusterIPPassthroughDirective{
			LeaseID:      other,
			ServiceName:  "udp",
			Port:         80,
			ExternalPort: 80,
			SharingKey:   "shared",
			Protocol:     manifest.UDP,
		})
		s.metalMock.AssertNumberOfCalls(t, "CreateIPPassthrough", 3)
		s.metalMock.AssertNumberOfCalls(t, "PurgeIPPassthrough", 2)
	})
}
