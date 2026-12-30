package types

import (
	"context"

	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

const (
	PubSubTopicLeasesStatus    = "leases-status"
	PubSubTopicProviderStatus  = "provider-status"
	PubSubTopicClusterStatus   = "cluster-status"
	PubSubTopicBidengineStatus = "bidengine-status"
	PubSubTopicManifestStatus  = "manifest-status"
	PubSubTopicInventoryStatus = "inventory-status"
)

type AccountQuerier interface {
	GetAccountPublicKey(context.Context, sdk.Address) (cryptotypes.PubKey, error)
}

// ProviderSigner signs inventory payloads and broadcasts messages for the provider.
type ProviderSigner interface {
	Address() sdk.AccAddress
	Sign(context.Context, []byte) ([]byte, error)
	Broadcast(context.Context, ...sdk.Msg) (*sdk.TxResponse, error)
}
