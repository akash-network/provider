package cluster

import (
	"testing"
	"time"

	"github.com/boz/go-lifecycle"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	manifest "pkg.akt.dev/go/manifest/v2beta3"
	apclient "pkg.akt.dev/go/provider/client"
	"pkg.akt.dev/go/testutil"
	"pkg.akt.dev/go/util/pubsub"

	cmocks "github.com/akash-network/provider/mocks/cluster"

	ctypes "github.com/akash-network/provider/cluster/types/v1beta3"
	"github.com/akash-network/provider/event"
	"github.com/akash-network/provider/session"
)

func TestMonitorInstantiate(t *testing.T) {
	myLog := testutil.Logger(t)
	bus := pubsub.NewBus()

	client := &cmocks.Client{}
	deployment := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: &manifest.Group{},
	}

	statusResult := &apclient.LeaseStatus{}
	client.On("LeaseStatus", mock.Anything, deployment.LeaseID()).Return(statusResult, nil)
	client.On("ScheduledPods", mock.Anything, deployment.LeaseID()).Return(map[string]uint32{}, nil)
	mySession := session.New(myLog, nil, nil, -1)

	lc := lifecycle.New()
	myDeploymentManager := &deploymentManager{
		bus:        bus,
		session:    mySession,
		client:     client,
		deployment: deployment,
		log:        myLog,
		lc:         lc,
		config:     NewDefaultConfig(),
	}
	monitor := newDeploymentMonitor(myDeploymentManager)
	require.NotNil(t, monitor)

	monitor.lc.Shutdown(nil)
}

func TestMonitorHealthcheckDisabledWhenPeriodZero(t *testing.T) {
	config := NewDefaultConfig()
	require.Zero(t, config.MonitorHealthcheckPeriod)
	require.Zero(t, config.MonitorHealthcheckPeriodJitter)

	monitor := &deploymentMonitor{
		config: config,
	}

	var tickch <-chan time.Time
	require.NotPanics(t, func() {
		tickch = monitor.scheduleHealthcheck()
	})
	require.Nil(t, tickch)
}

func TestMonitorSendsClusterDeploymentPending(t *testing.T) {
	const serviceName = "test"
	myLog := testutil.Logger(t)
	bus := pubsub.NewBus()

	group := &manifest.Group{}
	group.Services = make(manifest.Services, 1)
	group.Services[0].Name = serviceName
	group.Services[0].Expose = make([]manifest.ServiceExpose, 1)
	group.Services[0].Expose[0].ExternalPort = 2000
	group.Services[0].Expose[0].Proto = manifest.TCP
	group.Services[0].Expose[0].Port = 40000
	group.Services[0].Count = 1
	client := &cmocks.Client{}
	deployment := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: group,
	}

	statusResult := make(map[string]*apclient.ServiceStatus)
	client.On("LeaseStatus", mock.Anything, deployment.LeaseID()).Return(statusResult, nil)
	client.On("ScheduledPods", mock.Anything, deployment.LeaseID()).Return(map[string]uint32{}, nil)
	mySession := session.New(myLog, nil, nil, -1)

	sub, err := bus.Subscribe()
	require.NoError(t, err)
	lc := lifecycle.New()
	myDeploymentManager := &deploymentManager{
		bus:        bus,
		session:    mySession,
		client:     client,
		deployment: deployment,
		log:        myLog,
		lc:         lc,
		config:     NewDefaultConfig(),
	}
	monitor := newDeploymentMonitor(myDeploymentManager)
	require.NotNil(t, monitor)

	ev := <-sub.Events()
	result := ev.(event.ClusterDeployment)
	require.Equal(t, deployment.LeaseID(), result.LeaseID)
	require.Equal(t, event.ClusterDeploymentPending, result.Status)

	monitor.lc.Shutdown(nil)
}

func TestMonitorSendsClusterDeploymentDeployedWhenUnhealthyPodsAreScheduled(t *testing.T) {
	const serviceName = "test"
	myLog := testutil.Logger(t)
	bus := pubsub.NewBus()

	group := &manifest.Group{}
	group.Services = make(manifest.Services, 1)
	group.Services[0].Name = serviceName
	group.Services[0].Expose = make([]manifest.ServiceExpose, 1)
	group.Services[0].Expose[0].ExternalPort = 2000
	group.Services[0].Expose[0].Proto = manifest.TCP
	group.Services[0].Expose[0].Port = 40000
	group.Services[0].Count = 1
	client := &cmocks.Client{}
	deployment := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: group,
	}

	statusResult := make(map[string]*apclient.ServiceStatus)
	client.On("LeaseStatus", mock.Anything, deployment.LeaseID()).Return(statusResult, nil)
	client.On("ScheduledPods", mock.Anything, deployment.LeaseID()).Return(map[string]uint32{serviceName: 1}, nil)
	mySession := session.New(myLog, nil, nil, -1)

	sub, err := bus.Subscribe()
	require.NoError(t, err)
	lc := lifecycle.New()
	myDeploymentManager := &deploymentManager{
		bus:        bus,
		session:    mySession,
		client:     client,
		deployment: deployment,
		log:        myLog,
		lc:         lc,
		config:     NewDefaultConfig(),
	}
	monitor := newDeploymentMonitor(myDeploymentManager)
	require.NotNil(t, monitor)

	ev := <-sub.Events()
	result := ev.(event.ClusterDeployment)
	require.Equal(t, deployment.LeaseID(), result.LeaseID)
	require.Equal(t, event.ClusterDeploymentDeployed, result.Status)

	monitor.lc.Shutdown(nil)
}

func TestMonitorSendsClusterDeploymentDeployed(t *testing.T) {
	const serviceName = "test"
	myLog := testutil.Logger(t)
	bus := pubsub.NewBus()

	group := &manifest.Group{}
	group.Services = make(manifest.Services, 1)
	group.Services[0].Name = serviceName
	group.Services[0].Expose = make([]manifest.ServiceExpose, 1)
	group.Services[0].Expose[0].ExternalPort = 2000
	group.Services[0].Expose[0].Proto = manifest.TCP
	group.Services[0].Expose[0].Port = 40000
	group.Services[0].Count = 3
	client := &cmocks.Client{}
	deployment := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: group,
	}

	statusResult := make(map[string]*apclient.ServiceStatus)
	statusResult[serviceName] = &apclient.ServiceStatus{
		Name:               serviceName,
		Available:          3,
		Total:              3,
		URIs:               nil,
		ObservedGeneration: 0,
		Replicas:           0,
		UpdatedReplicas:    0,
		ReadyReplicas:      0,
		AvailableReplicas:  0,
	}
	client.On("LeaseStatus", mock.Anything, deployment.LeaseID()).Return(statusResult, nil)
	client.On("ScheduledPods", mock.Anything, deployment.LeaseID()).Return(map[string]uint32{serviceName: 3}, nil)
	mySession := session.New(myLog, nil, nil, -1)

	sub, err := bus.Subscribe()
	require.NoError(t, err)
	lc := lifecycle.New()
	myDeploymentManager := &deploymentManager{
		bus:        bus,
		session:    mySession,
		client:     client,
		deployment: deployment,
		log:        myLog,
		lc:         lc,
		config:     NewDefaultConfig(),
	}
	monitor := newDeploymentMonitor(myDeploymentManager)
	require.NotNil(t, monitor)

	ev := <-sub.Events()
	result := ev.(event.ClusterDeployment)
	require.Equal(t, deployment.LeaseID(), result.LeaseID)
	require.Equal(t, event.ClusterDeploymentDeployed, result.Status)

	monitor.lc.Shutdown(nil)
}

func TestMonitorSendsClusterDeploymentPendingWhenAvailablePodsAreNotScheduled(t *testing.T) {
	const serviceName = "test"
	myLog := testutil.Logger(t)
	bus := pubsub.NewBus()

	group := &manifest.Group{Services: manifest.Services{{Name: serviceName, Count: 1}}}
	client := &cmocks.Client{}
	deployment := &ctypes.Deployment{
		Lid:    testutil.LeaseID(t),
		MGroup: group,
	}

	statusResult := map[string]*apclient.ServiceStatus{serviceName: {Name: serviceName, Available: 1, Total: 1}}
	client.On("LeaseStatus", mock.Anything, deployment.LeaseID()).Return(statusResult, nil)
	client.On("ScheduledPods", mock.Anything, deployment.LeaseID()).Return(map[string]uint32{}, nil).Once()
	client.On("ScheduledPods", mock.Anything, deployment.LeaseID()).Return(map[string]uint32{serviceName: 1}, nil)

	config := NewDefaultConfig()
	config.MonitorRetryPeriod = 10 * time.Millisecond
	config.MonitorRetryPeriodJitter = time.Millisecond

	sub, err := bus.Subscribe()
	require.NoError(t, err)
	monitor := newDeploymentMonitor(&deploymentManager{
		bus:        bus,
		session:    session.New(myLog, nil, nil, -1),
		client:     client,
		deployment: deployment,
		log:        myLog,
		lc:         lifecycle.New(),
		config:     config,
	})

	ev := <-sub.Events()
	require.Equal(t, event.ClusterDeploymentPending, ev.(event.ClusterDeployment).Status)

	// the monitor keeps checking until the pods are on a node
	ev = <-sub.Events()
	require.Equal(t, event.ClusterDeploymentDeployed, ev.(event.ClusterDeployment).Status)

	monitor.lc.Shutdown(nil)
}
