package bidengine

import (
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	clientmocks "pkg.akt.dev/go/mocks/node/client"
	providermocks "pkg.akt.dev/go/mocks/node/client/provider"
	ptypes "pkg.akt.dev/go/node/provider/v1beta4"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
)

func TestProviderAttributesRefreshOnDecodedUpdate(t *testing.T) {
	scaffold := setupProviderAttributesTestScaffold(t, time.Hour, func(s *providerAttributesTestScaffold) *clientmocks.QueryClient {
		client := &clientmocks.QueryClient{}
		providers := &providermocks.QueryClient{}
		client.On("Provider").Return(providers, nil)
		request := &ptypes.QueryProviderRequest{Owner: s.provider.Owner}
		for _, value := range []string{"old", "new"} {
			providers.On("Provider", mock.Anything, request).Return(&ptypes.QueryProviderResponse{
				Provider: ptypes.Provider{
					Owner: s.provider.Owner,
					Attributes: attrtypes.Attributes{
						{
							Key:   "region",
							Value: value,
						},
					},
				},
			}, nil).Once()
		}
		return client
	})
	defer scaffold.stop(t)

	attrs, err := scaffold.service.GetAttributes()
	require.NoError(t, err)
	require.Equal(t, "old", attrs[0].Value)
	raw, err := sdk.TypedEventToEvent(&ptypes.EventProviderUpdated{Owner: scaffold.provider.Owner})
	require.NoError(t, err)
	decoded, err := sdk.ParseTypedEvent(abci.Event(raw))
	require.NoError(t, err)
	require.NoError(t, scaffold.bus.Publish(decoded))

	require.Eventually(t, func() bool {
		attrs, err := scaffold.service.GetAttributes()
		return err == nil && len(attrs) == 1 && attrs[0].Value == "new"
	}, 2*time.Second, 10*time.Millisecond, "decoded chain events must refresh provider attributes")
}
