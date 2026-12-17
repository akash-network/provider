package cluster

import (
	"context"
	"math/rand"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	mv1 "pkg.akt.dev/go/node/market/v1"
	mvbeta "pkg.akt.dev/go/node/market/v1beta5"

	"github.com/boz/go-lifecycle"

	"cosmossdk.io/log"
	sdk "github.com/cosmos/cosmos-sdk/types"

	aclient "pkg.akt.dev/go/node/client/v1beta3"
	"pkg.akt.dev/go/util/pubsub"
	"pkg.akt.dev/node/v2/util/runner"

	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	"github.com/akash-network/provider/event"
	"github.com/akash-network/provider/session"
	"github.com/akash-network/provider/tools/fromctx"
)

var (
	deploymentHealthCheckCounter = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_deployment_monitor_health",
	}, []string{"state"})
)

type deploymentMonitor struct {
	bus     pubsub.Bus
	session session.Session
	client  Client

	deployment ctypes.IDeployment

	attempts uint
	log      log.Logger
	lc       lifecycle.Lifecycle

	config Config
}

func newDeploymentMonitor(dm *deploymentManager) *deploymentMonitor {
	m := &deploymentMonitor{
		bus:        dm.bus,
		session:    dm.session,
		client:     dm.client,
		deployment: dm.deployment,
		log:        dm.log.With("module", "deployment-monitor"),
		lc:         lifecycle.New(),
		config:     dm.config,
	}

	go m.lc.WatchChannel(dm.lc.ShuttingDown())
	go m.run()

	return m
}

func (m *deploymentMonitor) shutdown() {
	m.lc.ShutdownAsync(nil)
}

func (m *deploymentMonitor) done() <-chan struct{} {
	return m.lc.Done()
}

func (m *deploymentMonitor) run() {
	defer m.lc.ShutdownCompleted()
	ctx, cancel := context.WithCancel(context.Background())

	var (
		runch   <-chan runner.Result
		closech <-chan runner.Result
	)

	tickch := m.scheduleRetry()

	prevStatus := event.ClusterDeploymentUnknown

loop:
	for {
		select {
		case err := <-m.lc.ShutdownRequest():
			m.lc.ShutdownInitiated(err)
			break loop

		case <-tickch:
			tickch = nil
			runch = m.runCheck(ctx)

		case result := <-runch:
			runch = nil

			if err := result.Error(); err != nil {
				deploymentHealthCheckCounter.WithLabelValues("err").Inc()
				m.log.Error("monitor check", "err", err)
			}

			check := result.Value().(monitorCheck)
			healthy := check.healthy

			currStatus := event.ClusterDeploymentPending
			if check.scheduled {
				currStatus = event.ClusterDeploymentDeployed
			}

			if healthy {
				m.attempts = 0
				if check.scheduled {
					tickch = m.scheduleHealthcheck()
				} else {
					tickch = m.scheduleRetry()
				}

				deploymentHealthCheckCounter.WithLabelValues("up").Inc()
			} else {
				deploymentHealthCheckCounter.WithLabelValues("down").Inc()
				m.log.Info("check result", "ok", false, "attempt", m.attempts)
			}

			if currStatus != prevStatus {
				m.publishStatus(currStatus)
				prevStatus = currStatus
			}

			if !healthy {
				if m.attempts <= m.config.MonitorMaxRetries {
					// unhealthy.  retry
					tickch = m.scheduleRetry()
					break
				}

				m.log.Error("deployment failed.  closing lease.")
				deploymentHealthCheckCounter.WithLabelValues("failed").Inc()
				closech = m.runCloseLease(ctx)
			}
		case <-closech:
			closech = nil
		}
	}
	cancel()

	if runch != nil {
		<-runch
	}

	if closech != nil {
		<-closech
	}
}

func (m *deploymentMonitor) runCheck(ctx context.Context) <-chan runner.Result {
	m.attempts++
	return runner.Do(func() runner.Result {
		return runner.NewResult(m.doCheck(ctx))
	})
}

// monitorCheck reports a lease's health and whether its pods are on nodes.
// Scheduled pods already count against node capacity, even when they are crashing.
type monitorCheck struct {
	healthy   bool
	scheduled bool
}

func (m *deploymentMonitor) doCheck(ctx context.Context) (monitorCheck, error) {
	ctx = fromctx.ApplyToContext(ctx, m.config.ClusterSettings)

	status, err := m.client.LeaseStatus(ctx, m.deployment.LeaseID())

	if err != nil {
		m.log.Error("lease status", "err", err)
		return monitorCheck{}, err
	}

	badsvc := 0

	for _, spec := range m.deployment.ManifestGroup().Services {
		service, foundService := status[spec.Name]
		if foundService {
			if uint32(service.Available) < spec.Count { // nolint: gosec
				badsvc++
				m.log.Debug("service available replicas below target",
					"service", spec.Name,
					"available", service.Available,
					"target", spec.Count,
				)
			}
		}

		if !foundService {
			badsvc++
			m.log.Debug("service status not found", "service", spec.Name)
		}
	}

	healthy := badsvc == 0

	return monitorCheck{healthy: healthy, scheduled: m.podsScheduled(ctx, healthy)}, nil
}

// podsScheduled falls back to the lease's health when the pods cannot be listed.
func (m *deploymentMonitor) podsScheduled(ctx context.Context, healthy bool) bool {
	scheduled, err := m.client.ScheduledPods(ctx, m.deployment.LeaseID())
	if err != nil {
		m.log.Error("scheduled pods", "err", err)
		return healthy
	}

	for _, spec := range m.deployment.ManifestGroup().Services {
		if scheduled[spec.Name] < spec.Count {
			return false
		}
	}

	return true
}

func (m *deploymentMonitor) runCloseLease(ctx context.Context) <-chan runner.Result {
	return runner.Do(func() runner.Result {
		// TODO: retry, timeout
		msg := &mvbeta.MsgCloseBid{
			ID:     m.deployment.LeaseID().BidID(),
			Reason: mv1.LeaseClosedReasonUnstable,
		}
		res, err := m.session.Client().Tx().BroadcastMsgs(ctx, []sdk.Msg{msg}, aclient.WithResultCodeAsError())
		if err != nil {
			m.log.Error("closing deployment", "err", err)
		} else {
			m.log.Info("bidding on lease closed")
		}
		return runner.NewResult(res, err)
	})
}

func (m *deploymentMonitor) publishStatus(status event.ClusterDeploymentStatus) {
	if err := m.bus.Publish(event.ClusterDeployment{
		LeaseID: m.deployment.LeaseID(),
		Group:   m.deployment.ManifestGroup(),
		Status:  status,
	}); err != nil {
		m.log.Error("publishing manifest group deployed event", "err", err, "status", status)
	}
}

func (m *deploymentMonitor) scheduleRetry() <-chan time.Time {
	return m.schedule(m.config.MonitorRetryPeriod, m.config.MonitorRetryPeriodJitter)
}

func (m *deploymentMonitor) scheduleHealthcheck() <-chan time.Time {
	if m.config.MonitorHealthcheckPeriod <= 0 {
		return nil
	}

	return m.schedule(m.config.MonitorHealthcheckPeriod, m.config.MonitorHealthcheckPeriodJitter)
}

func (m *deploymentMonitor) schedule(minTime, jitter time.Duration) <-chan time.Time {
	period := minTime
	if jitter > 0 {
		period += time.Duration(rand.Int63n(int64(jitter))) // nolint: gosec
	}

	return time.After(period)
}
