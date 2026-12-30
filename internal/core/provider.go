package core

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/wille/haprovider/internal/metrics"
	"github.com/wille/haprovider/internal/rpc"
)

// DefaultRateLimitBackoff is how long a provider that rate limits a healthcheck,
// or whose quota is used up, is left alone when it doesn't say for how long.
const DefaultRateLimitBackoff = 30 * time.Second

// DefaultRateLimitPause is how long a provider that rate limits a request is
// paused when it doesn't say for how long. Short, as the usual limit is a number
// of requests per second.
const DefaultRateLimitPause = 5 * time.Second
const DefaultNodeVersionRetention = time.Hour
const DefaultConnectionTimeout = 10 * time.Second

// DefaultUnsupportedMethodTTL is how long a provider is skipped for a method it
// reported it does not support before we re-probe it. It's a var (not a const)
// so tests can lower it.
var DefaultUnsupportedMethodTTL = 30 * time.Minute

type Provider struct {

	// Name of the provider
	Name string `yaml:"name"`

	// HTTP endpoint to use for the provider
	Http string `yaml:"http"`

	// Websocket endpoint to use for the provider
	Ws string `yaml:"ws"`

	// Headers to send with the requests
	Headers map[string]string `yaml:"headers,omitempty"`

	// The timeout for the provider. Use Endpoint.GetTimeout() to get the actual timeout
	Timeout time.Duration `yaml:"timeout,omitempty"`

	// Endpoint this provider belongs to
	Endpoint *Endpoint

	RateLimitedUntil time.Time
	attempt          int

	online bool

	// The time the provider last changed state (online or offline)
	lastStateChange time.Time

	// height is the provider's latest block height report, from a healthcheck
	// that got past the chain checks.
	height HeightReport

	// reporting is whether height still says where the chain is: false until
	// the first report, and after a healthcheck fails before reaching the
	// height checks (unreachable, rate limited, syncing, wrong chain), so
	// other providers aren't measured against it.
	reporting bool

	// lastAdvance is when the reported height last went up.
	lastAdvance time.Time

	// The latest client version observed for the provider
	clientVersion string

	// checkRequested holds a request for a healthcheck (see RequestFailed).
	// Created on first use. Guarded by m.
	checkRequested chan struct{}

	// lastWsFailure is when a WebSocket connection to the provider last failed
	// to open.
	lastWsFailure time.Time

	// pausedUntil is until when the provider is only used if no other can be,
	// because it rate limited a request (see pause).
	pausedUntil time.Time

	m sync.Mutex

	versionsSeen map[string]time.Time

	// unsupportedMethods records methods this provider has reported it does not
	// support, keyed to the time the flag was set. Entries older than
	// DefaultUnsupportedMethodTTL are re-probed. Guarded by m.
	unsupportedMethods map[string]time.Time
}

// Logger returns a structured logger tagged with the endpoint and provider name.
func (p *Provider) Logger() *slog.Logger {
	return slog.With("provider", fmt.Sprintf("%s/%s", p.Endpoint.Name, p.Name))
}

func (p *Provider) GetTimeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return DefaultConnectionTimeout
}

func (p *Provider) GetCurrentConnectionAttempts() int {
	p.m.Lock()
	defer p.m.Unlock()
	return p.attempt
}

func (p *Provider) GetNextCheckTime() time.Time {
	p.m.Lock()
	defer p.m.Unlock()
	return p.RateLimitedUntil
}

// MarkUnhealthy takes the provider offline after a failed healthcheck. Only
// healthchecks do: a request that fails calls RequestFailed instead.
func (p *Provider) MarkUnhealthy(err error) {
	p.m.Lock()
	defer p.m.Unlock()

	var rl *rpc.ErrorRateLimited
	if errors.As(err, &rl) {
		retryAfter := rl.RetryAfter
		if retryAfter <= 0 {
			retryAfter = DefaultRateLimitBackoff
		}
		p.RateLimitedUntil = time.Now().Add(retryAfter)
	}

	metrics.RecordProviderHealth(p.Endpoint.Name, p.Name, false)
	metrics.SetProviderUptime(p.Endpoint.Name, p.Name, 0)

	if !p.online {
		p.attempt++

		if p.lastStateChange.IsZero() {
			p.lastStateChange = time.Now()
		}

		return
	}

	p.lastStateChange = time.Now()
	p.online = false
	// Read p.attempt directly: we already hold p.m, and GetCurrentConnectionAttempts
	// would try to lock it again (deadlock).
	p.Logger().Info("provider lost", "error", err, "attempt", p.attempt)
}

// RequestFailed reports that the provider failed a request. That doesn't take
// it offline: the request may be what's wrong, and one client could otherwise
// take the provider away from all the others. It has the provider's healthcheck
// run now instead of at the next interval, which takes it offline if it really
// is down.
//
// A rate limit pauses the provider instead: it isn't down, and a healthcheck
// now would likely be rate limited too.
func (p *Provider) RequestFailed(err error) {
	// Already offline: a request that was in flight when it went. The
	// healthcheck is on it.
	if !p.IsOnline() {
		return
	}

	var rl *rpc.ErrorRateLimited
	if errors.As(err, &rl) {
		p.pause(rl)
		return
	}

	p.Logger().Warn("provider failed a request", "error", err)

	select {
	case p.checks() <- struct{}{}:
	default: // one is already on its way
	}
}

// pause has requests go to the endpoint's other providers for as long as the
// provider asked (see Endpoint.InOrder).
func (p *Provider) pause(rl *rpc.ErrorRateLimited) {
	d := rl.RetryAfter
	if d <= 0 {
		d = DefaultRateLimitPause
	}

	p.m.Lock()
	defer p.m.Unlock()

	now := time.Now()
	if !now.Before(p.pausedUntil) {
		p.Logger().Warn("provider rate limited a request, pausing it", "error", rl, "pause", d.String())
	}
	if until := now.Add(d); until.After(p.pausedUntil) {
		p.pausedUntil = until
	}
}

// PausedUntil returns until when the provider is, or was last, paused by a rate
// limit, or the zero time if it hasn't been since it came online.
func (p *Provider) PausedUntil() time.Time {
	p.m.Lock()
	defer p.m.Unlock()
	return p.pausedUntil
}

// CheckRequested returns a channel that receives when a failed request wants
// the provider's healthcheck run now (see RequestFailed).
func (p *Provider) CheckRequested() <-chan struct{} {
	return p.checks()
}

func (p *Provider) checks() chan struct{} {
	p.m.Lock()
	defer p.m.Unlock()
	if p.checkRequested == nil {
		p.checkRequested = make(chan struct{}, 1)
	}
	return p.checkRequested
}

// WsFailed reports that a WebSocket connection to the provider failed to open.
func (p *Provider) WsFailed(err error) {
	p.m.Lock()
	p.lastWsFailure = time.Now()
	p.m.Unlock()

	p.RequestFailed(err)
}

// LastWsFailure returns when a WebSocket connection to the provider last failed
// to open, or the zero time if none has.
func (p *Provider) LastWsFailure() time.Time {
	p.m.Lock()
	defer p.m.Unlock()
	return p.lastWsFailure
}

// MarkHealthy marks the provider online. took is how long the successful
// connection or healthcheck attempt took.
func (p *Provider) MarkHealthy(took time.Duration) {
	p.m.Lock()
	defer p.m.Unlock()

	if p.online {
		return
	}

	p.online = true
	p.lastStateChange = time.Now()
	p.attempt = 0
	p.RateLimitedUntil = time.Time{}
	p.pausedUntil = time.Time{}

	metrics.RecordProviderHealth(p.Endpoint.Name, p.Name, true)
	// Just came online; the healthcheck loop refreshes the growing value.
	metrics.SetProviderUptime(p.Endpoint.Name, p.Name, 0)

	// GetChainID takes the endpoint lock, not p.m, so calling it while we hold
	// p.m is safe (lock order is always p.m -> Endpoint.mu, never the reverse).
	p.Logger().Info("provider connected", "client_version", p.clientVersion, "chain_id", p.Endpoint.GetChainID(), "block_height", p.height.Height, "took", took.Round(time.Millisecond).String())

}

// MarkMethodUnsupported records that this provider reported it does not support
// method, so failover skips it for that method (until the TTL re-probes it).
// Capability is independent of health, so this is not cleared by MarkHealthy.
func (p *Provider) MarkMethodUnsupported(method string) {
	if method == "" {
		return
	}

	p.m.Lock()
	defer p.m.Unlock()

	if p.unsupportedMethods == nil {
		p.unsupportedMethods = make(map[string]time.Time)
	}
	if _, ok := p.unsupportedMethods[method]; !ok {
		p.Logger().Info("method not supported by provider", "method", method)
	}
	p.unsupportedMethods[method] = time.Now()
}

// SupportsMethod reports whether this provider may be used for method. A method
// previously flagged unsupported returns false until DefaultUnsupportedMethodTTL
// elapses, after which the flag is cleared (lazy re-probe) and it returns true.
func (p *Provider) SupportsMethod(method string) bool {
	p.m.Lock()
	defer p.m.Unlock()

	t, ok := p.unsupportedMethods[method]
	if !ok {
		return true
	}
	if time.Since(t) > DefaultUnsupportedMethodTTL {
		delete(p.unsupportedMethods, method)
		return true
	}
	return false
}

// HandleTooManyRequests returns the rate limit error for a 429 or 402 response,
// with how long the provider wants us to back off, if it said. A request that
// fails with it pauses the provider (see RequestFailed), and a healthcheck that
// does takes it offline (see MarkUnhealthy).
func (p *Provider) HandleTooManyRequests(res *http.Response) error {
	err := &rpc.ErrorRateLimited{Message: "too many requests"}
	if res == nil {
		return err
	}

	if sec, convErr := strconv.Atoi(res.Header.Get("Retry-After")); convErr == nil && sec > 0 {
		err.RetryAfter = time.Duration(sec) * time.Second
		err.Message = fmt.Sprintf("retry after %s", err.RetryAfter)
	} else if res.StatusCode == http.StatusPaymentRequired {
		// The quota is used up, which doesn't pass in a few seconds.
		err.RetryAfter = DefaultRateLimitBackoff
		err.Message = "quota used up"
	}
	return err
}

func (p *Provider) IsOnline() bool {
	p.m.Lock()
	defer p.m.Unlock()
	return p.online
}

// GetLastStateChange returns the time the provider last came online.
func (p *Provider) GetLastStateChange() time.Time {
	p.m.Lock()
	defer p.m.Unlock()
	return p.lastStateChange
}

// HeightReport is a block height a provider reported in a healthcheck, and
// when.
type HeightReport struct {
	Height uint64
	At     time.Time
}

// RecordHeight records the block height the provider reported at now, in a
// healthcheck that got past the chain checks. It returns the report before
// this one (zero if there was none) and when the height last went up.
func (p *Provider) RecordHeight(height uint64, now time.Time) (prev HeightReport, lastAdvance time.Time) {
	p.m.Lock()
	defer p.m.Unlock()

	prev = p.height
	if p.lastAdvance.IsZero() || height > prev.Height {
		p.lastAdvance = now
	}
	p.height = HeightReport{Height: height, At: now}
	p.reporting = true
	metrics.SetProviderBlockHeight(p.Endpoint.Name, p.Name, height)

	return prev, p.lastAdvance
}

// StopReporting marks the provider's latest height as no longer saying where
// the chain is, so other providers aren't measured against it until it
// reports again. The report itself is kept, so a stalled provider that drops
// out and comes back at the same height is still seen as stalled.
func (p *Provider) StopReporting() {
	p.m.Lock()
	defer p.m.Unlock()
	p.reporting = false
	metrics.ClearProviderBlockHeight(p.Endpoint.Name, p.Name)
}

// Height returns the provider's latest height report, and whether it still
// says where the chain is (see StopReporting).
func (p *Provider) Height() (HeightReport, bool) {
	p.m.Lock()
	defer p.m.Unlock()
	return p.height, p.reporting
}

// ClientVersion returns the node software version reported by the provider.
func (p *Provider) ClientVersion() string {
	p.m.Lock()
	defer p.m.Unlock()
	return p.clientVersion
}

func (p *Provider) SetClientVersion(v string) {
	p.m.Lock()
	defer p.m.Unlock()

	if p.versionsSeen == nil {
		p.versionsSeen = make(map[string]time.Time)
	}

	if p.clientVersion != "" && p.versionsSeen[v].IsZero() {
		p.Logger().Info("new version seen", "client_version", v, "total_versions_seen", len(p.versionsSeen))
	}

	for k, t := range p.versionsSeen {
		if time.Since(t) > DefaultNodeVersionRetention {
			p.Logger().Info("version not seen for a while", "client_version", k, "total_versions_seen", len(p.versionsSeen))
			delete(p.versionsSeen, k)
		}
	}

	p.versionsSeen[v] = time.Now()
	p.clientVersion = v

}
