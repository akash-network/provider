package grpc

import (
	"context"
	"testing"

	"cosmossdk.io/log"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"pkg.akt.dev/go/util/ctxlog"
	ajwt "pkg.akt.dev/go/util/jwt"

	"github.com/akash-network/provider/utils/httperror"
)

func TestAuthInterceptorAllowsNoAuthorizationHeader(t *testing.T) {
	serverCtx := ctxlog.WithLogger(context.Background(), log.NewNopLogger())
	interceptor := authInterceptor(serverCtx)
	handlerCalled := false

	resp, err := interceptor(context.Background(), nil, &grpc.UnaryServerInfo{}, func(ctx context.Context, _ any) (any, error) {
		handlerCalled = true
		require.Equal(t, ajwt.AccessTypeNone, ClaimsFromCtx(ctx).Leases.Access)

		return "ok", nil
	})

	require.NoError(t, err)
	require.Equal(t, "ok", resp)
	require.True(t, handlerCalled)
}

func TestAuthInterceptorRejectsInvalidBearerToken(t *testing.T) {
	serverCtx := ctxlog.WithLogger(t.Context(), log.NewNopLogger())
	interceptor := authInterceptor(serverCtx)
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("authorization", "Bearer not-a-jwt"))

	_, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
		t.Fatal("handler called")
		return nil, nil
	})
	require.ErrorIs(t, err, httperror.ErrJWTInvalid)
}

func TestAuthInterceptorRejectsMultipleAuthorizationHeaders(t *testing.T) {
	serverCtx := ctxlog.WithLogger(context.Background(), log.NewNopLogger())
	interceptor := authInterceptor(serverCtx)
	ctx := metadata.NewIncomingContext(
		context.Background(),
		metadata.Pairs(
			"authorization", "Bearer token-a",
			"authorization", "Bearer token-b",
		),
	)

	_, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
		t.Fatal("handler called")
		return nil, nil
	})

	require.ErrorIs(t, err, httperror.ErrInvalidAuthHeader)
}
