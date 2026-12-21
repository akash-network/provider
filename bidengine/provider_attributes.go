package bidengine

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/boz/go-lifecycle"

	"pkg.akt.dev/go/util/pubsub"

	"github.com/akash-network/provider/session"

	atypes "pkg.akt.dev/go/node/audit/v1"
	ptypes "pkg.akt.dev/go/node/provider/v1beta4"
	atrtypes "pkg.akt.dev/go/node/types/attributes/v1"
)

const (
	attrFetchRetryPeriod = 5 * time.Second
	attrReqTimeout       = 5 * time.Second
)

var (
	errShuttingDown = errors.New("provider attribute signature service is shutting down")

	invalidProviderPattern = regexp.MustCompile("^.*invalid provider: address not found.*$")
)

type pendingAuditorQuery struct {
	requests    []auditedAttrRequest
	invalidated bool
}

type auditedAttrRequest struct {
	auditor   string
	successCh chan<- atypes.AuditedProviders
	errCh     chan<- error
}

type providerAttrEntry struct {
	providerAttr atypes.AuditedProviders
	at           time.Time
}

type auditedAttrResult struct {
	auditor      string
	providerAttr atypes.AuditedProviders
	err          error
}

type ProviderAttrSignatureService interface {
	GetAuditorAttributeSignatures(auditor string) (atypes.AuditedProviders, error)
	GetAttributes() (atrtypes.Attributes, error)
}

type providerAttrSignatureService struct {
	providerAddr string
	lc           lifecycle.Lifecycle
	session      session.Session
	sub          pubsub.Subscriber
	wg           sync.WaitGroup

	currAttr       chan atrtypes.Attributes
	requests       chan auditedAttrRequest
	auditorResults chan auditedAttrResult

	data    map[string]providerAttrEntry
	pending map[string]*pendingAuditorQuery
	ttl     time.Duration
}

func newProviderAttrSignatureService(s session.Session, bus pubsub.Bus) (*providerAttrSignatureService, error) {
	return newProviderAttrSignatureServiceInternal(s, bus, 18*time.Hour)
}

func newProviderAttrSignatureServiceInternal(s session.Session, bus pubsub.Bus, ttl time.Duration) (*providerAttrSignatureService, error) {
	subscriber, err := bus.Subscribe()
	if err != nil {
		return nil, err
	}
	retval := &providerAttrSignatureService{
		providerAddr:   s.Provider().Owner,
		lc:             lifecycle.New(),
		session:        s,
		requests:       make(chan auditedAttrRequest),
		auditorResults: make(chan auditedAttrResult),
		data:           make(map[string]providerAttrEntry),
		pending:        make(map[string]*pendingAuditorQuery),
		currAttr:       make(chan atrtypes.Attributes),
		sub:            subscriber,
		ttl:            ttl,
	}

	go retval.run()

	return retval, nil
}

func (pass *providerAttrSignatureService) run() {
	defer pass.sub.Close()
	defer pass.lc.ShutdownCompleted()

	ctx, cancel := context.WithCancel(context.Background())

	var (
		attrs     atrtypes.Attributes
		sendAttrs chan<- atrtypes.Attributes
		fetch     <-chan *ptypes.QueryProviderResponse
		retry     <-chan time.Time
	)
	refresh := true

loop:
	for {
		if refresh && fetch == nil {
			fetch = pass.fetchAttributes(ctx)
			refresh = false
			retry = nil
			// Only serve a snapshot once the latest update has been applied.
			sendAttrs = nil
		}

		select {
		case ev := <-pass.sub.Events():
			switch ev := ev.(type) {
			case *atypes.EventTrustedAuditorCreated:
				if ev.Owner == pass.providerAddr {
					pass.purgeAuditor(ev.Auditor)
				}
			case *atypes.EventTrustedAuditorDeleted:
				if ev.Owner == pass.providerAddr {
					pass.purgeAuditor(ev.Auditor)
				}
			case *ptypes.EventProviderUpdated:
				if ev.Owner == pass.providerAddr {
					refresh = true
				}
			}
		case <-pass.lc.ShutdownRequest():
			pass.lc.ShutdownInitiated(nil)
			break loop
		case request := <-pass.requests:
			pass.addRequest(ctx, request)
		case result := <-pass.auditorResults:
			pass.completeAuditorQuery(ctx, result)
		case sendAttrs <- attrs:
		case result := <-fetch:
			fetch = nil
			if refresh {
				// A newer update arrived while this query was running.
				continue
			}
			if result == nil {
				retry = time.After(attrFetchRetryPeriod)
				continue
			}
			attrs = result.Provider.Attributes
			sendAttrs = pass.currAttr
		case <-retry:
			refresh = true
		}
	}

	cancel()
	pass.wg.Wait()
}

func (pass *providerAttrSignatureService) purgeAuditor(auditor string) {
	delete(pass.data, auditor)
	if query := pass.pending[auditor]; query != nil {
		query.invalidated = true
	}
}

func (pass *providerAttrSignatureService) completeAuditorQuery(ctx context.Context, result auditedAttrResult) {
	query := pass.pending[result.auditor]
	if query.invalidated {
		// Keep all waiters and discard both stale signatures and stale errors.
		query.invalidated = false
		pass.startAuditorQuery(ctx, result.auditor)
		return
	}
	delete(pass.pending, result.auditor)

	if result.err != nil {
		for _, req := range query.requests {
			req.errCh <- result.err
		}
		return
	}

	pass.data[result.auditor] = providerAttrEntry{
		providerAttr: result.providerAttr,
		at:           time.Now(),
	}

	for _, req := range query.requests {
		req.successCh <- result.providerAttr
	}

	pass.trimCache()
}

func providerAttrSize(entries atypes.AuditedProviders) int {
	size := 0
	for _, x := range entries {
		size += len(x.Attributes)
	}
	return size
}

func (pass *providerAttrSignatureService) trimCache() {
	const maxEntries = 50000

	toDelete := make([]string, 0, 4)
	now := time.Now()
	size := 0
	for auditor, entry := range pass.data {
		elapsed := now.Sub(entry.at)
		expired := elapsed > pass.ttl
		if expired {
			toDelete = append(toDelete, auditor)
		} else {
			size += providerAttrSize(entry.providerAttr)
		}
	}

	// Remove expired entries
	for _, auditor := range toDelete {
		delete(pass.data, auditor)
	}
	toDelete = nil

	// Check if size is larger than what is wanted
	if size > maxEntries {
		pass.session.Log().Info("provider attr. cache size too large, pruning", "size", size)
	} else {
		return
	}

	// Remove approx. half of the stored values
	const target = maxEntries / 2
	size = 0
	// Map iteration order in golang is random
	for auditor, entry := range pass.data {
		size += providerAttrSize(entry.providerAttr)
		toDelete = append(toDelete, auditor)
		if size >= target {
			break
		}
	}

	// Delete entries to get the size back down
	for _, auditor := range toDelete {
		delete(pass.data, auditor)
	}
}

func (pass *providerAttrSignatureService) startAuditorQuery(ctx context.Context, auditor string) {
	pass.wg.Go(func() {
		result := pass.fetchAuditor(ctx, auditor)
		select {
		case pass.auditorResults <- result:
		case <-ctx.Done():
		}
	})
}

func (pass *providerAttrSignatureService) fetchAuditor(ctx context.Context, auditor string) auditedAttrResult {
	req := &atypes.QueryProviderAuditorRequest{
		Owner:   pass.providerAddr,
		Auditor: auditor,
	}

	pass.session.Log().Info("fetching provider auditor attributes", "auditor", req.Auditor, "provider", req.Owner)
	result, err := pass.session.Client().Query().Audit().ProviderAuditorAttributes(ctx, req)
	if err != nil {
		// Error type is always "errors.fundamental" so use pattern matching here
		if invalidProviderPattern.MatchString(err.Error()) {
			return auditedAttrResult{auditor: auditor} // No data
		}
		return auditedAttrResult{auditor: auditor, err: err}
	}

	value := result.GetProviders()
	pass.session.Log().Info("got auditor attributes", "auditor", auditor, "size", providerAttrSize(value))

	return auditedAttrResult{
		auditor:      auditor,
		providerAttr: value,
	}
}

func (pass *providerAttrSignatureService) addRequest(ctx context.Context, request auditedAttrRequest) {
	entry, present := pass.data[request.auditor]

	if present { // Cached value is present
		elapsed := time.Since(entry.at) // Check if it is too old
		if elapsed < pass.ttl {
			request.successCh <- entry.providerAttr
			pass.session.Log().Debug("reused auditor attributes", "auditor", request.auditor, "elapsed", elapsed)
			return
		}
	}

	query := pass.pending[request.auditor]
	if query == nil {
		query = &pendingAuditorQuery{}
		pass.pending[request.auditor] = query
		pass.startAuditorQuery(ctx, request.auditor)
	}
	query.requests = append(query.requests, request)
}

func (pass *providerAttrSignatureService) GetAuditorAttributeSignatures(auditor string) (atypes.AuditedProviders, error) {
	successCh := make(chan atypes.AuditedProviders, 1)
	errCh := make(chan error, 1)
	req := auditedAttrRequest{
		auditor:   auditor,
		successCh: successCh,
		errCh:     errCh,
	}

	select {
	case pass.requests <- req:
	case <-pass.lc.ShuttingDown():
		return nil, errShuttingDown
	}

	select {
	case <-pass.lc.ShuttingDown():
		return nil, errShuttingDown
	case err := <-errCh:
		return nil, err
	case result := <-successCh:
		return result, nil
	}
}

func (pass *providerAttrSignatureService) GetAttributes() (atrtypes.Attributes, error) {
	select {
	case <-pass.lc.ShuttingDown():
		return nil, errShuttingDown
	case <-time.After(attrReqTimeout):
		return nil, context.DeadlineExceeded
	case attrs := <-pass.currAttr:
		return attrs, nil
	}
}

func (pass *providerAttrSignatureService) fetchAttributes(ctx context.Context) <-chan *ptypes.QueryProviderResponse {
	ch := make(chan *ptypes.QueryProviderResponse, 1)
	pass.wg.Go(func() {
		req := &ptypes.QueryProviderRequest{Owner: pass.providerAddr}
		result, err := pass.session.Client().Query().Provider().Provider(ctx, req)
		if err != nil {
			pass.session.Log().Error("fetching provider attributes", "provider", req.Owner, "err", err)
			ch <- nil
			return
		}
		pass.session.Log().Info("fetched provider attributes", "provider", req.Owner)
		ch <- result
	})
	return ch
}
