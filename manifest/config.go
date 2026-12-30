package manifest

import "time"

const DefaultBroadcastTimeout = 30 * time.Second

type ServiceConfig struct {
	HTTPServicesRequireAtLeastOneHost bool
	ManifestTimeout                   time.Duration
	BroadcastTimeout                  time.Duration
	RPCQueryTimeout                   time.Duration
	// RPCQueryMaxRetries is how many times a failed chain read is retried before its
	// error reaches the requests waiting for it. 0 disables retries.
	RPCQueryMaxRetries uint
	// RPCQueryRetryPeriod is the wait between chain read retries.
	RPCQueryRetryPeriod time.Duration
	CachedResultMaxAge  time.Duration
}
