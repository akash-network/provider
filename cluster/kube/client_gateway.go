package kube

import (
	"context"
	"errors"
	"fmt"

	mtypes "pkg.akt.dev/go/node/market/v1"
	metricsutils "pkg.akt.dev/node/util/metrics"

	"github.com/akash-network/provider/cluster/kube/builder"
	"github.com/akash-network/provider/cluster/kube/gateway"
	chostname "github.com/akash-network/provider/cluster/types/v1beta3/clients/hostname"
)

var errGatewayProviderUnavailable = errors.New("kube: gateway provider unavailable")

// gatewayImplementation resolves the Gateway API implementation on first use, so
// only a process that renders routes reads the Gateway. A failure is not cached.
func (c *client) gatewayImplementation(ctx context.Context) (gateway.GatewayProvider, error) {
	c.gatewayMu.Lock()
	defer c.gatewayMu.Unlock()

	if c.gatewayImpl == nil {
		impl, err := gateway.ResolveProvider(ctx, c.dc, c.gatewayProvider, c.gatewayNamespace, c.gatewayName, c.log)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errGatewayProviderUnavailable, err)
		}
		c.gatewayImpl = impl
	}

	return c.gatewayImpl, nil
}

// httpRouteMetricsObserver implements gateway.HTTPRouteObserver for metrics tracking.
type httpRouteMetricsObserver struct{}

func (httpRouteMetricsObserver) OnCreate(err error) {
	metricsutils.IncCounterVecWithLabelValues(kubeCallsCounter, "gateway-httproutes-create", err)
}

func (httpRouteMetricsObserver) OnUpdate(err error) {
	metricsutils.IncCounterVecWithLabelValues(kubeCallsCounter, "gateway-httproutes-update", err)
}

func (httpRouteMetricsObserver) OnDelete(err error) {
	metricsutils.IncCounterVecWithLabelValues(kubeCallsCounter, "gateway-httproutes-delete", err)
}

var _ gateway.HTTPRouteObserver = httpRouteMetricsObserver{}

func (c *client) ConnectHostnameToDeployment(ctx context.Context, directive chostname.ConnectToDeploymentDirective) error {
	impl, err := c.gatewayImplementation(ctx)
	if err != nil {
		return err
	}

	log := c.log.With("lid", directive.LeaseID)

	routeName := directive.Hostname
	ns := builder.LidNS(directive.LeaseID)

	log.Info("creating HTTPRoute via Gateway API",
		"route_name", routeName,
		"ns", ns,
		"gateway_name", c.gatewayName,
		"gateway_namespace", c.gatewayNamespace,
		"implementation", impl.Name())

	config := gateway.HTTPRouteConfig{
		GatewayName:      c.gatewayName,
		GatewayNamespace: c.gatewayNamespace,
		Provider:         impl,
	}

	return gateway.CreateOrUpdateHTTPRoute(ctx, c.dc, config, directive, httpRouteMetricsObserver{})
}

func (c *client) RemoveHostnameFromDeployment(ctx context.Context, hostname string, leaseID mtypes.LeaseID, allowMissing bool) error {
	ns := builder.LidNS(leaseID)
	return gateway.DeleteHTTPRoute(ctx, c.dc, ns, hostname, allowMissing, httpRouteMetricsObserver{})
}

func (c *client) GetHostnameDeploymentConnections(ctx context.Context) ([]chostname.LeaseIDConnection, error) {
	return gateway.ListHTTPRouteConnections(ctx, c.dc)
}
