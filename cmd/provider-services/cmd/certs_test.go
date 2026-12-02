package cmd

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

type fakeAccountQuery struct {
	acc *authtypes.BaseAccount
	err error
}

func (f fakeAccountQuery) Account(context.Context, *authtypes.QueryAccountRequest, ...grpc.CallOption) (*authtypes.QueryAccountResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	any, err := codectypes.NewAnyWithValue(f.acc)
	if err != nil {
		return nil, err
	}
	return &authtypes.QueryAccountResponse{Account: any}, nil
}

func TestLookupAccountPubKey(t *testing.T) {
	registry := codectypes.NewInterfaceRegistry()
	authtypes.RegisterInterfaces(registry)

	pk := secp256k1.GenPrivKey().PubKey()
	addr := sdk.AccAddress(pk.Address())

	t.Run("account with pubkey", func(t *testing.T) {
		acc := authtypes.NewBaseAccount(addr, pk, 1, 0)
		got, retry, err := lookupAccountPubKey(context.Background(), fakeAccountQuery{acc: acc}, registry, addr)
		require.NoError(t, err)
		require.False(t, retry)
		require.True(t, pk.Equals(got))
	})

	t.Run("account without pubkey is not found and not retried", func(t *testing.T) {
		acc := authtypes.NewBaseAccount(addr, nil, 1, 0)
		got, retry, err := lookupAccountPubKey(context.Background(), fakeAccountQuery{acc: acc}, registry, addr)
		require.ErrorIs(t, err, os.ErrNotExist)
		require.False(t, retry)
		require.Nil(t, got)
	})

	t.Run("query failure is retried", func(t *testing.T) {
		_, retry, err := lookupAccountPubKey(context.Background(), fakeAccountQuery{err: errors.New("unavailable")}, registry, addr)
		require.Error(t, err)
		require.True(t, retry)
	})
}
