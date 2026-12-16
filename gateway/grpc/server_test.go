package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/troian/pubsub"
	"google.golang.org/grpc"
	providerv1 "pkg.akt.dev/go/provider/v1"

	"github.com/akash-network/provider/tools/fromctx"
)

type unsubBus struct {
	pubsub.PubSub
	unsubbed chan struct{}
}

func (b *unsubBus) Unsub(ch <-chan interface{}, topics ...string) {
	b.PubSub.Unsub(ch, topics...)
	close(b.unsubbed)
}

type statusStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *statusStream) Context() context.Context      { return s.ctx }
func (s *statusStream) Send(*providerv1.Status) error { return nil }

func TestStreamStatusUnsubscribesOnDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &unsubBus{PubSub: pubsub.New(ctx, 10), unsubbed: make(chan struct{})}
	gm := &grpcProviderV1{ctx: context.WithValue(ctx, fromctx.CtxKeyPubSub, pubsub.PubSub(bus))}

	streamCtx, disconnect := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- gm.StreamStatus(nil, &statusStream{ctx: streamCtx}) }()

	disconnect()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("StreamStatus did not return")
	}

	select {
	case <-bus.unsubbed:
	default:
		t.Fatal("StreamStatus did not unsubscribe")
	}
}
