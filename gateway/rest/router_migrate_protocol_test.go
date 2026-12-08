package rest

import (
	"net/http"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	mtypes "pkg.akt.dev/go/node/market/v1"
	ajwt "pkg.akt.dev/go/util/jwt"

	clusterutil "github.com/akash-network/provider/cluster/util"
	crd "github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
)

func TestEndpointMigrationJWTChecksEveryProtocol(t *testing.T) {
	for _, allowUDP := range []bool{false, true} {
		name := "unauthorized UDP blocks the entire batch"
		if allowUDP {
			name = "all sources authorized"
		}
		t.Run(name, func(t *testing.T) {
			runRouterTest(t, []routerTestAuth{routerTestAuthJWT}, func(test *routerTest, _ http.Header) {
				owner := sdk.AccAddress(test.ckey.PubKey().Address())
				provider := sdk.AccAddress(test.pkey.PubKey().Address())
				source := mtypes.LeaseID{
					Owner:    owner.String(),
					Provider: provider.String(),
					DSeq:     10,
					GSeq:     1,
					OSeq:     1,
				}
				destination := source
				destination.DSeq = 20
				udp := source
				udp.DSeq = 30
				sharingKey := clusterutil.MakeIPSharingKey(source, "primary")
				group := crd.ManifestGroup{
					Services: []crd.ManifestService{
						{
							Name: "web",
							Expose: []crd.ManifestServiceExpose{
								{
									Port:         80,
									ExternalPort: 80,
									Proto:        "TCP",
									Global:       true,
									IP:           "primary",
								},
							},
						},
					},
				}
				test.clusterService.On("FindActiveLease", mock.Anything, owner, uint64(20), uint32(1)).Return(true, destination, group, nil).Once()
				test.pcclient.On("LeaseIDs", mock.Anything).Return([]mtypes.LeaseID{source, udp}, nil).Once()
				for _, id := range []mtypes.LeaseID{source, udp} {
					protocol := "TCP"
					if id == udp {
						protocol = "UDP"
					}
					test.pcclient.On("GetDeclaredIPs", mock.Anything, id).Return([]crd.ProviderLeasedIPSpec{
						{
							LeaseID:      crd.LeaseIDFromAkash(id),
							SharingKey:   sharingKey,
							ExternalPort: 80,
							Protocol:     protocol,
						},
					}, nil).Once()
				}
				var deployments []ajwt.PermissionDeployment
				ids := []uint64{10, 20}
				if allowUDP {
					ids = append(ids, 30)
				}
				for _, dseq := range ids {
					deployments = append(deployments, ajwt.PermissionDeployment{
						DSeq:     dseq,
						Services: []string{"web"},
						Scope:    ajwt.PermissionScopes{ajwt.PermissionScopeIPMigrate},
					})
				}
				leases := ajwt.Leases{
					Access: ajwt.AccessTypeGranular,
					Permissions: ajwt.Permissions{
						{
							Provider:    provider,
							Access:      ajwt.AccessTypeGranular,
							Deployments: deployments,
						},
					},
				}
				expected := http.StatusUnauthorized
				if allowUDP {
					expected = http.StatusOK
					test.pcclient.On("DeclareIP", mock.Anything, destination, "web", uint32(80), uint32(80), mock.Anything, sharingKey, true, &source).Return(nil).Once()
				}
				body := endpointMigrateRequestBody{
					EndpointsToMigrate: []string{"primary"},
					DestinationDSeq:    20,
					DestinationGSeq:    1,
				}
				require.Equal(t, expected, scopedJWTRequest(t, test, http.MethodPost, "/endpoint/migrate", body, leases))
				if !allowUDP {
					test.pcclient.AssertNotCalled(t, "DeclareIP", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				}
				test.clusterService.AssertExpectations(t)
				test.pcclient.AssertExpectations(t)
			})
		})
	}
}
