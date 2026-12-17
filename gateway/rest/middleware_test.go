package rest

import (
	"net/http"
	"net/http/httptest"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
)

func TestRequestGettersWithoutValues(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	require.NotPanics(t, func() {
		require.False(t, requestLogFollow(req))
		require.Nil(t, requestLogTailLines(req))
		require.Empty(t, requestService(req))
		require.Empty(t, requestServices(req))
		require.Nil(t, requestProvider(req))
		require.Nil(t, requestOwner(req))
		require.Nil(t, requestClaims(req))
		require.Zero(t, requestLeaseID(req))
		require.Zero(t, requestDeploymentID(req))
	})
}

func TestAuthMiddlewareRejectsMissingValues(t *testing.T) {
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("handler must not be reached")
	})
	chain := authorizeProviderMiddleware(requireOwner(requireLeaseID(next)))

	serve := func(h http.Handler, req *http.Request) int {
		w := httptest.NewRecorder()
		require.NotPanics(t, func() { h.ServeHTTP(w, req) })
		return w.Code
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	require.Equal(t, http.StatusInternalServerError, serve(chain, req))
	require.Equal(t, http.StatusUnauthorized, serve(chain, withValue(req, providerContextKey, sdk.AccAddress("provider"))))
	require.Equal(t, http.StatusUnauthorized, serve(requireOwner(next), req))
}
