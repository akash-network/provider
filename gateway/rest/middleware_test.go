package rest

import (
	"net/http"
	"net/http/httptest"
	"testing"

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
