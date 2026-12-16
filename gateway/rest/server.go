package rest

import (
	"context"
	"net"
	"net/http"
	"time"

	"cosmossdk.io/log"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/akash-network/provider"
	gwutils "github.com/akash-network/provider/gateway/utils"
)

func NewServer(
	ctx context.Context,
	log log.Logger,
	pclient provider.Client,
	cquery gwutils.CertGetter,
	sni string,
	address string,
	pid sdk.Address,
	clusterConfig map[interface{}]interface{},
) (*http.Server, error) {
	log = log.With("module", "gateway-rest")

	tlsCfg, err := gwutils.NewServerTLSConfig(ctx, cquery, sni)
	if err != nil {
		return nil, err
	}

	srv := &http.Server{
		Addr:              address,
		ReadHeaderTimeout: 3 * time.Second,
		Handler:           newRouter(log, pid, pclient, clusterConfig),
		BaseContext: func(_ net.Listener) context.Context {
			return ctx
		},
		TLSConfig: tlsCfg,
	}

	return srv, nil
}
