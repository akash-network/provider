package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	mtypes "pkg.akt.dev/go/node/market/v1"
	ajwt "pkg.akt.dev/go/util/jwt"

	clustertypes "github.com/akash-network/provider/cluster/types/v1beta3"
	chostname "github.com/akash-network/provider/cluster/types/v1beta3/clients/hostname"
	clusterutil "github.com/akash-network/provider/cluster/util"
	crd "github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
)

func scopedJWTRequest(t *testing.T, test *routerTest, method, path string, body interface{}, leases ajwt.Leases) int {
	t.Helper()
	owner := sdk.AccAddress(test.ckey.PubKey().Address())
	now := time.Now()
	claims := ajwt.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    owner.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute)),
		},
		Version: "v1",
		Leases:  leases,
	}
	require.NoError(t, claims.Validate())
	token, err := jwt.NewWithClaims(ajwt.SigningMethodES256K, &claims).SignedString(&testJwtSigner{
		key:  test.ckey,
		addr: owner,
	})
	require.NoError(t, err)
	data, err := json.Marshal(body)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, test.host.String()+path, bytes.NewReader(data))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentTypeJSON)
	response, err := test.gwclient.NewReqClient(req.Context()).Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	return response.StatusCode
}

func TestMigrationJWTScopes(t *testing.T) {
	for _, endpoint := range []struct {
		name  string
		path  string
		scope ajwt.PermissionScope
	}{
		{
			name:  "hostname",
			path:  "/hostname/migrate",
			scope: ajwt.PermissionScopeHostnameMigrate,
		},
		{
			name:  "endpoint",
			path:  "/endpoint/migrate",
			scope: ajwt.PermissionScopeIPMigrate,
		},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			oppositeScope := ajwt.PermissionScopeIPMigrate
			if endpoint.scope == oppositeScope {
				oppositeScope = ajwt.PermissionScopeHostnameMigrate
			}
			for _, tc := range []struct {
				name         string
				access       ajwt.AccessType
				scopes       ajwt.PermissionScopes
				deployments  []ajwt.PermissionDeployment
				lookup       bool
				sourceLookup bool
				sourceError  bool
				sourceAbsent bool
				batch        bool
				status       int
			}{
				{
					name:   "status-only token cannot migrate",
					access: ajwt.AccessTypeScoped,
					scopes: ajwt.PermissionScopes{ajwt.PermissionScopeStatus},
					status: http.StatusUnauthorized,
				},
				{
					name:   "logs-only token cannot migrate",
					access: ajwt.AccessTypeScoped,
					scopes: ajwt.PermissionScopes{ajwt.PermissionScopeLogs},
					status: http.StatusUnauthorized,
				},
				{
					name:   "opposite migration scope cannot migrate",
					access: ajwt.AccessTypeScoped,
					scopes: ajwt.PermissionScopes{oppositeScope},
					status: http.StatusUnauthorized,
				},
				{
					name:   "correct scoped token can migrate",
					access: ajwt.AccessTypeScoped,
					scopes: ajwt.PermissionScopes{endpoint.scope},
					lookup: true,
					status: http.StatusOK,
				},
				{
					name:   "source-only token cannot migrate to another deployment",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  10,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
					},
					status: http.StatusUnauthorized,
				},
				{
					name:   "destination-only token cannot take another deployment resource",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  20,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
					},
					lookup:       true,
					sourceLookup: true,
					status:       http.StatusUnauthorized,
				},
				{
					name:   "granular read-only token cannot migrate",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  10,
							Scope: ajwt.PermissionScopes{ajwt.PermissionScopeLogs},
						},
						{
							DSeq:  20,
							Scope: ajwt.PermissionScopes{ajwt.PermissionScopeStatus},
						},
					},
					status: http.StatusUnauthorized,
				},
				{
					name:   "token with both deployments can migrate",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  10,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
						{
							DSeq:  20,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
					},
					lookup:       true,
					sourceLookup: true,
					status:       http.StatusOK,
				},
				{
					name:   "destination group restriction is enforced",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  10,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
						{
							DSeq:  20,
							GSeq:  2,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
					},
					lookup: true,
					status: http.StatusUnauthorized,
				},
				{
					name:   "source group restriction is enforced",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  10,
							GSeq:  2,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
						{
							DSeq:  20,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
					},
					lookup:       true,
					sourceLookup: true,
					status:       http.StatusUnauthorized,
				},
				{
					name:   "one unauthorized source rejects the entire batch",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  10,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
						{
							DSeq:  20,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
					},
					lookup:       true,
					sourceLookup: true,
					batch:        true,
					status:       http.StatusUnauthorized,
				},
				{
					name:   "unresolved source cannot migrate with a granular token",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  10,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
						{
							DSeq:  20,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
					},
					lookup:       true,
					sourceLookup: true,
					sourceAbsent: true,
					status:       http.StatusUnauthorized,
				},
				{
					name:   "source lookup failure cannot migrate",
					access: ajwt.AccessTypeGranular,
					deployments: []ajwt.PermissionDeployment{
						{
							DSeq:  10,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
						{
							DSeq:  20,
							Scope: ajwt.PermissionScopes{endpoint.scope},
						},
					},
					lookup:       true,
					sourceLookup: true,
					sourceError:  true,
					status:       http.StatusInternalServerError,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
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
						unauthorized := source
						unauthorized.DSeq = 30
						hostnamesToMigrate := []string{"app.example.com"}
						endpointsToMigrate := []string{"primary"}
						if tc.batch {
							hostnamesToMigrate = append(hostnamesToMigrate, "blocked.example.com")
							endpointsToMigrate = append(endpointsToMigrate, "blocked")
						}
						leases := ajwt.Leases{
							Access: tc.access,
							Scope:  tc.scopes,
						}
						if tc.access == ajwt.AccessTypeGranular {
							deployments := append([]ajwt.PermissionDeployment(nil), tc.deployments...)
							for i := range deployments {
								deployments[i].Services = []string{"web"}
							}
							leases.Permissions = ajwt.Permissions{
								{
									Provider:    provider,
									Access:      ajwt.AccessTypeGranular,
									Deployments: deployments,
								},
							}
						}
						group := crd.ManifestGroup{
							Name: "test",
							Services: []crd.ManifestService{
								{
									Name: "web",
									Expose: []crd.ManifestServiceExpose{
										{
											Port:         80,
											ExternalPort: 80,
											Proto:        "TCP",
											Global:       true,
											Hosts:        hostnamesToMigrate,
											IP:           "primary",
										},
										{
											Port:         81,
											ExternalPort: 81,
											Proto:        "TCP",
											Global:       true,
											IP:           "unrequested",
										},
									},
								},
							},
						}
						if tc.batch {
							group.Services[0].Expose = append(group.Services[0].Expose, crd.ManifestServiceExpose{
								Port:         82,
								ExternalPort: 82,
								Proto:        "TCP",
								Global:       true,
								IP:           "blocked",
							})
						}
						if tc.lookup {
							test.clusterService.On("FindActiveLease", mock.Anything, owner, uint64(20), uint32(1)).Return(true, destination, group, nil).Once()
						} else {
							test.clusterService.On("FindActiveLease", mock.Anything, owner, uint64(20), uint32(1)).Return(true, destination, group, nil).Maybe()
						}
						var lookupErr error
						if tc.sourceError {
							lookupErr = errors.New("source lookup failed")
						}
						if tc.sourceLookup {
							if endpoint.name == "hostname" {
								hostnames := []chostname.ActiveHostname{
									{
										ID:       source,
										Hostname: "app.example.com",
									},
								}
								if tc.sourceAbsent {
									hostnames = nil
								}
								if tc.batch {
									hostnames = append(hostnames, chostname.ActiveHostname{
										ID:       unauthorized,
										Hostname: "blocked.example.com",
									})
								}
								test.pcclient.On("AllHostnames", mock.Anything).Return(hostnames, lookupErr).Once()
							} else {
								ids := []mtypes.LeaseID{source}
								if tc.batch {
									ids = append(ids, unauthorized)
									test.pcclient.On("GetDeclaredIPs", mock.Anything, unauthorized).Return([]crd.ProviderLeasedIPSpec{
										{
											LeaseID:      crd.LeaseIDFromAkash(unauthorized),
											SharingKey:   clusterutil.MakeIPSharingKey(unauthorized, "blocked"),
											ExternalPort: 82,
											Protocol:     "TCP",
										},
									}, nil).Once()
								}
								test.pcclient.On("LeaseIDs", mock.Anything).Return(ids, lookupErr).Once()
								if lookupErr == nil {
									endpoints := []crd.ProviderLeasedIPSpec{
										{
											LeaseID:      crd.LeaseIDFromAkash(source),
											SharingKey:   clusterutil.MakeIPSharingKey(source, "primary"),
											ExternalPort: 80,
											Protocol:     "TCP",
										},
									}
									if tc.sourceAbsent {
										endpoints = nil
									}
									test.pcclient.On("GetDeclaredIPs", mock.Anything, source).Return(endpoints, nil).Once()
								}
							}
						}
						var expectedSource *mtypes.LeaseID
						var expectedSources map[string]mtypes.LeaseID
						if tc.access == ajwt.AccessTypeGranular {
							expectedSource = &source
							expectedSources = map[string]mtypes.LeaseID{"app.example.com": source}
						}
						if tc.status == http.StatusOK {
							if endpoint.name == "hostname" {
								test.hostnameClient.On("PrepareHostnamesForTransfer", mock.Anything, []string{"app.example.com"}, destination, expectedSources).Return(nil).Once()
								test.clusterService.On("TransferHostname", mock.Anything, destination, "app.example.com", "web", uint32(80), expectedSource).Return(nil).Once()
							} else {
								test.pcclient.On("DeclareIP", mock.Anything, destination, "web", uint32(80), uint32(80), mock.Anything, clusterutil.MakeIPSharingKey(destination, "primary"), true, expectedSource).Return(nil).Once()
							}
						} else if endpoint.name == "hostname" {
							test.hostnameClient.On("PrepareHostnamesForTransfer", mock.Anything, []string{"app.example.com"}, destination, mock.Anything).Return(nil).Maybe()
							test.clusterService.On("TransferHostname", mock.Anything, destination, "app.example.com", "web", uint32(80), mock.Anything).Return(nil).Maybe()
						} else {
							test.pcclient.On("DeclareIP", mock.Anything, destination, "web", uint32(80), uint32(80), mock.Anything, clusterutil.MakeIPSharingKey(destination, "primary"), true, mock.Anything).Return(nil).Maybe()
							test.pcclient.On("DeclareIP", mock.Anything, destination, "web", uint32(81), uint32(81), mock.Anything, clusterutil.MakeIPSharingKey(destination, "unrequested"), true, mock.Anything).Return(nil).Maybe()
						}
						body := map[string]interface{}{
							"destination_dseq": 20,
							"destination_gseq": 1,
						}
						if endpoint.name == "hostname" {
							body["hostnames_to_migrate"] = hostnamesToMigrate
						} else {
							body["endpoints_to_migrate"] = endpointsToMigrate
						}
						require.Equal(t, tc.status, scopedJWTRequest(t, test, http.MethodPost, endpoint.path, body, leases))
						if !tc.lookup {
							test.clusterService.AssertNotCalled(t, "FindActiveLease", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
						}
						if tc.status != http.StatusOK {
							test.hostnameClient.AssertNotCalled(t, "PrepareHostnamesForTransfer", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
							test.clusterService.AssertNotCalled(t, "TransferHostname", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
							test.pcclient.AssertNotCalled(t, "DeclareIP", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
						}
						test.clusterService.AssertExpectations(t)
						test.hostnameClient.AssertExpectations(t)
						test.pcclient.AssertExpectations(t)
					})
				})
			}
		})
	}
}

func TestServiceStatusJWTRequiresStatusScope(t *testing.T) {
	for _, scope := range []ajwt.PermissionScope{ajwt.PermissionScopeLogs, ajwt.PermissionScopeStatus} {
		t.Run(string(scope), func(t *testing.T) {
			runRouterTest(t, []routerTestAuth{routerTestAuthJWT}, func(test *routerTest, _ http.Header) {
				lease := mtypes.LeaseID{
					Owner:    sdk.AccAddress(test.ckey.PubKey().Address()).String(),
					Provider: sdk.AccAddress(test.pkey.PubKey().Address()).String(),
					DSeq:     10,
					GSeq:     1,
					OSeq:     1,
				}
				expected := http.StatusUnauthorized
				test.pcclient.On("ServiceStatus", mock.Anything, lease, "web").Return(nil, nil).Maybe()
				if scope == ajwt.PermissionScopeStatus {
					expected = http.StatusOK
				}
				leases := ajwt.Leases{
					Access: ajwt.AccessTypeScoped,
					Scope:  ajwt.PermissionScopes{scope},
				}
				require.Equal(t, expected, scopedJWTRequest(t, test, http.MethodGet, "/lease/10/1/1/service/web/status", nil, leases))
				if scope != ajwt.PermissionScopeStatus {
					test.pcclient.AssertNotCalled(t, "ServiceStatus", mock.Anything, mock.Anything, mock.Anything)
				}
				test.pcclient.AssertExpectations(t)
			})
		})
	}
}

func TestHostnameMigrationJWTTransfersDuplicatesOnce(t *testing.T) {
	for _, hostnames := range [][]string{
		{"app.example.com", "app.example.com", "second.example.com"},
		{"app.example.com", "second.example.com", "app.example.com"},
	} {
		t.Run(strings.Join(hostnames, ","), func(t *testing.T) {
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
				unique := []string{"app.example.com", "second.example.com"}
				group := crd.ManifestGroup{
					Services: []crd.ManifestService{
						{
							Name: "web",
							Expose: []crd.ManifestServiceExpose{
								{
									Port:  80,
									Hosts: unique,
								},
							},
						},
					},
				}
				sources := map[string]mtypes.LeaseID{
					unique[0]: source,
					unique[1]: source,
				}
				test.clusterService.On("FindActiveLease", mock.Anything, owner, uint64(20), uint32(1)).Return(true, destination, group, nil).Once()
				test.pcclient.On("AllHostnames", mock.Anything).Return([]chostname.ActiveHostname{
					{
						ID:       source,
						Hostname: unique[0],
					},
					{
						ID:       source,
						Hostname: unique[1],
					},
				}, nil).Once()
				test.hostnameClient.On("PrepareHostnamesForTransfer", mock.Anything, mock.Anything, destination, sources).Return(nil).Once()
				transferred := make(map[string]bool)
				for _, hostname := range unique {
					test.clusterService.On("TransferHostname", mock.Anything, destination, hostname, "web", uint32(80), &source).
						Return(func(context.Context, mtypes.LeaseID, string, string, uint32, *mtypes.LeaseID) error {
							if transferred[hostname] {
								return clustertypes.ErrMigrationSourceChanged
							}
							transferred[hostname] = true
							return nil
						})
				}
				leases := ajwt.Leases{
					Access: ajwt.AccessTypeGranular,
					Permissions: ajwt.Permissions{
						{
							Provider: provider,
							Access:   ajwt.AccessTypeGranular,
							Deployments: []ajwt.PermissionDeployment{
								{
									DSeq:     source.DSeq,
									Services: []string{"web"},
									Scope:    ajwt.PermissionScopes{ajwt.PermissionScopeHostnameMigrate},
								},
								{
									DSeq:     destination.DSeq,
									Services: []string{"web"},
									Scope:    ajwt.PermissionScopes{ajwt.PermissionScopeHostnameMigrate},
								},
							},
						},
					},
				}
				body := migrateRequestBody{
					HostnamesToMigrate: hostnames,
					DestinationDSeq:    destination.DSeq,
					DestinationGSeq:    destination.GSeq,
				}
				require.Equal(t, http.StatusOK, scopedJWTRequest(t, test, http.MethodPost, "/hostname/migrate", body, leases))
				test.hostnameClient.AssertCalled(t, "PrepareHostnamesForTransfer", mock.Anything, unique, destination, sources)
				test.clusterService.AssertNumberOfCalls(t, "TransferHostname", len(unique))
				test.clusterService.AssertExpectations(t)
				test.hostnameClient.AssertExpectations(t)
				test.pcclient.AssertExpectations(t)
			})
		})
	}
}
