package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mtypes "pkg.akt.dev/go/node/market/v1"
	"pkg.akt.dev/go/testutil"

	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
)

func TestHostnameMigrationChecksCurrentReservations(t *testing.T) {
	for _, moved := range []bool{false, true} {
		for _, simple := range []bool{false, true} {
			t.Run(fmt.Sprintf("moved=%t/simple=%t", moved, simple), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				source := testutil.LeaseID(t)
				destination := source
				destination.DSeq++
				current := source
				if moved {
					current.DSeq += 2
				}
				var service ctypes.HostnameServiceClient
				if simple {
					service = NewSimpleHostnames()
				} else {
					hs, err := newHostnameService(ctx, Config{}, nil)
					require.NoError(t, err)
					defer func() {
						cancel()
						<-hs.lc.Done()
					}()
					service = hs
				}
				hostnames := []string{"first.example.com", "second.example.com"}
				if moved {
					hostnames = hostnames[:1]
				}
				_, err := service.ReserveHostnames(ctx, hostnames, source)
				require.NoError(t, err)
				if moved {
					_, err = service.ReserveHostnames(ctx, []string{"second.example.com"}, current)
					require.NoError(t, err)
				}
				sources := map[string]mtypes.LeaseID{
					"first.example.com":  source,
					"second.example.com": source,
				}
				err = service.PrepareHostnamesForTransfer(ctx, []string{"first.example.com", "second.example.com"}, destination, sources)
				if moved {
					require.ErrorIs(t, err, ctypes.ErrMigrationSourceChanged)
					withheld, err := service.ReserveHostnames(ctx, []string{"first.example.com"}, source)
					require.NoError(t, err)
					require.Empty(t, withheld, "the earlier hostname in a rejected batch must not move")
					withheld, err = service.ReserveHostnames(ctx, []string{"second.example.com"}, current)
					require.NoError(t, err)
					require.Empty(t, withheld)
				} else {
					require.NoError(t, err)
					// Retrying after reservation preparation must remain possible.
					require.NoError(t, service.PrepareHostnamesForTransfer(ctx, []string{"first.example.com", "second.example.com"}, destination, sources))
					withheld, err := service.ReserveHostnames(ctx, []string{"first.example.com", "second.example.com"}, destination)
					require.NoError(t, err)
					require.Empty(t, withheld)
				}
			})
		}
	}
}
