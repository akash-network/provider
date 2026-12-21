package bidengine

import (
	"testing"
	"testing/synctest"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	clientmocks "pkg.akt.dev/go/mocks/node/client"
	auditmocks "pkg.akt.dev/go/mocks/node/client/audit"
	providermocks "pkg.akt.dev/go/mocks/node/client/provider"
	atypes "pkg.akt.dev/go/node/audit/v1"
	ptypes "pkg.akt.dev/go/node/provider/v1beta4"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
	"pkg.akt.dev/go/util/pubsub"
)

func providerRegion(region string) attrtypes.Attributes {
	return attrtypes.Attributes{
		{
			Key:   "region",
			Value: region,
		},
	}
}

func TestProviderAttributesRefreshOnDecodedUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scaffold := setupProviderAttributesTestScaffold(t, time.Hour, func(s *providerAttributesTestScaffold) *clientmocks.QueryClient {
			client := &clientmocks.QueryClient{}
			providers := &providermocks.QueryClient{}
			client.On("Provider").Return(providers, nil)
			request := &ptypes.QueryProviderRequest{Owner: s.provider.Owner}
			for _, value := range []string{"old", "new"} {
				providers.On("Provider", mock.Anything, request).Return(&ptypes.QueryProviderResponse{
					Provider: ptypes.Provider{
						Owner:      s.provider.Owner,
						Attributes: providerRegion(value),
					},
				}, nil).Once()
			}
			return client
		})
		defer scaffold.stop(t)

		attrs, err := scaffold.service.GetAttributes()
		require.NoError(t, err)
		require.Equal(t, providerRegion("old"), attrs)
		synctest.Wait()

		raw, err := sdk.TypedEventToEvent(&ptypes.EventProviderUpdated{Owner: scaffold.provider.Owner})
		require.NoError(t, err)
		decoded, err := sdk.ParseTypedEvent(abci.Event(raw))
		require.NoError(t, err)
		require.NoError(t, scaffold.bus.Publish(decoded))
		synctest.Wait()

		attrs, err = scaffold.service.GetAttributes()
		require.NoError(t, err)
		require.Equal(t, providerRegion("new"), attrs, "the first read after refresh must be current")
	})
}

func TestProviderUpdateDuringFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan time.Time)
		providers := &providermocks.QueryClient{}
		scaffold := setupProviderAttributesTestScaffold(t, time.Hour, func(s *providerAttributesTestScaffold) *clientmocks.QueryClient {
			client := &clientmocks.QueryClient{}
			client.On("Provider").Return(providers, nil)
			req := &ptypes.QueryProviderRequest{Owner: s.provider.Owner}
			old := &ptypes.QueryProviderResponse{}
			old.Provider.Attributes = providerRegion("old")
			updated := &ptypes.QueryProviderResponse{}
			updated.Provider.Attributes = providerRegion("new")
			providers.On("Provider", mock.Anything, req).WaitUntil(release).Return(old, nil).Once()
			providers.On("Provider", mock.Anything, req).Return(nil, errForTest).Once()
			providers.On("Provider", mock.Anything, req).Return(updated, nil).Once()
			return client
		})
		defer scaffold.stop(t)
		synctest.Wait()

		for range 2 {
			require.NoError(t, scaffold.bus.Publish(&ptypes.EventProviderUpdated{Owner: scaffold.provider.Owner}))
		}
		synctest.Wait()
		providers.AssertNumberOfCalls(t, "Provider", 1)
		close(release)
		synctest.Wait()
		providers.AssertNumberOfCalls(t, "Provider", 2)

		// Start a read while the retry is pending. It must wait for fresh data.
		time.Sleep(attrFetchRetryPeriod / 2)
		attrs, err := scaffold.service.GetAttributes()
		require.NoError(t, err)
		require.Equal(t, providerRegion("new"), attrs)
		providers.AssertNumberOfCalls(t, "Provider", 3)
	})
}

func TestAuditorChangeDuringFetch(t *testing.T) {
	for _, event := range []string{"created", "deleted"} {
		t.Run(event, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testAuditorChangeDuringFetch(t, event)
			})
		})
	}
}

func testAuditorChangeDuringFetch(t *testing.T, event string) {
	release := make(chan time.Time)
	auditors := &auditmocks.QueryClient{}
	var change pubsub.Event
	old, current := &atypes.QueryProvidersResponse{}, &atypes.QueryProvidersResponse{}
	scaffold := setupProviderAttributesTestScaffold(t, time.Hour, func(s *providerAttributesTestScaffold) *clientmocks.QueryClient {
		client := &clientmocks.QueryClient{}
		providers := &providermocks.QueryClient{}
		client.On("Provider").Return(providers, nil)
		providers.On("Provider", mock.Anything, mock.Anything).Return(&ptypes.QueryProviderResponse{}, nil)
		client.On("Audit").Return(auditors, nil)
		req := &atypes.QueryProviderAuditorRequest{
			Owner:   s.provider.Owner,
			Auditor: s.auditorAddr.String(),
		}
		signed := atypes.AuditedProviders{
			{
				Owner:      req.Owner,
				Auditor:    req.Auditor,
				Attributes: providerRegion("signed"),
			},
		}
		if event == "created" {
			change = &atypes.EventTrustedAuditorCreated{
				Owner:   req.Owner,
				Auditor: req.Auditor,
			}
			current.Providers = signed
		} else {
			change = &atypes.EventTrustedAuditorDeleted{
				Owner:   req.Owner,
				Auditor: req.Auditor,
			}
			old.Providers = signed
		}
		auditors.On("ProviderAuditorAttributes", mock.Anything, req).WaitUntil(release).Return(old, nil).Once()
		auditors.On("ProviderAuditorAttributes", mock.Anything, req).Return(current, nil).Once()
		return client
	})
	defer scaffold.stop(t)

	auditor := scaffold.auditorAddr.String()
	results := make(chan auditedAttrResult, 2)
	query := func() {
		attrs, err := scaffold.service.GetAuditorAttributeSignatures(auditor)
		results <- auditedAttrResult{
			providerAttr: attrs,
			err:          err,
		}
	}

	// Queue one caller on either side of the trust change.
	go query()
	synctest.Wait()
	require.NoError(t, scaffold.bus.Publish(change))
	synctest.Wait()
	go query()
	synctest.Wait()
	auditors.AssertNumberOfCalls(t, "ProviderAuditorAttributes", 1)
	close(release)

	for range 2 {
		result := <-results
		require.NoError(t, result.err)
		require.Equal(t, current.Providers, result.providerAttr)
	}
	cached, err := scaffold.service.GetAuditorAttributeSignatures(auditor)
	require.NoError(t, err)
	require.Equal(t, current.Providers, cached)
	auditors.AssertNumberOfCalls(t, "ProviderAuditorAttributes", 2)
}
