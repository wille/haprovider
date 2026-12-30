package core_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	servertiming "github.com/mitchellh/go-server-timing"
	"github.com/stretchr/testify/assert"
	"github.com/wille/haprovider/internal"
	"github.com/wille/haprovider/internal/core"
	"github.com/wille/haprovider/internal/healthcheck"
	"github.com/wille/haprovider/internal/rpc"
	"github.com/wille/haprovider/internal/rpctest"
)

// ethBlockReq is a minimal single eth_blockNumber JSON-RPC request body.
const ethBlockReq = `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`

// proxyHTTP drives the HTTP RPC handler against an endpoint and returns the
// recorded response (the handler replaced the old ProxyHTTP helper).
func proxyHTTP(endpoint *core.Endpoint, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	internal.IncomingHttpRpcHandler(context.Background(), endpoint, w, r, &servertiming.Header{})
	return w
}

// TestInvalidChainID tests connecting to a provider with invalid chainID
func TestInvalidChainID(t *testing.T) {
	// Setup a test server that returns a different chainID (0x2 -> 2) than expected
	server := rpctest.NewServer(map[string]any{
		"web3_clientVersion": "geth/test",
		"eth_chainId":        "0x2",
		"eth_blockNumber":    "0x10",
		"eth_syncing":        false,
	}, nil)
	defer server.Close()

	// Create a provider expecting chainID 1
	provider := &core.Endpoint{
		ChainID: "1",
		Kind:    "eth",
		Providers: []*core.Provider{
			{
				Name: "test-invalid-chain",
				Http: server.URL,
			},
		},
	}

	// Initialize the endpoint status
	provider.Providers[0].Endpoint = provider
	err := healthcheck.Run(context.Background(), provider.Providers[0])

	// Verify the endpoint was marked as offline due to chainID mismatch
	assert.Error(t, err)
	assert.False(t, provider.Providers[0].IsOnline())
	assert.Contains(t, err.Error(), "chainId mismatch")

	// Verify no active endpoints are returned
	for _, p := range provider.Providers {
		assert.False(t, p.IsOnline())
	}
}

// TestRateLimitWithRetryAfter tests connecting to a provider that returns a 429 rate limit with retry-after header
func TestRateLimitWithRetryAfter(t *testing.T) {
	// Setup a test server that returns a 429 with a Retry-After header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "5") // Retry after 5 seconds
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"rate limit exceeded"}}`))
	}))
	defer server.Close()

	// Create a provider to test GetActiveEndpoints
	provider := &core.Endpoint{
		ChainID: "1",
		Providers: []*core.Provider{{
			Name: "test-rate-limit",
			Http: server.URL,
		}},
	}
	provider.Kind = core.KindEth
	provider.Providers[0].Endpoint = provider
	provider.Providers[0].MarkHealthy(0) // Start with the endpoint online

	// The only provider is rate-limited, so the request fails over to nothing.
	w := proxyHTTP(provider, ethBlockReq)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	// That didn't take it offline, only paused it...
	p := provider.Providers[0]
	pausedFor(t, p, 5*time.Second)

	// ...but its healthcheck being rate limited too does.
	p.MarkUnhealthy(healthcheck.Run(context.Background(), p))
	assert.False(t, p.IsOnline())

	// The Retry-After: 5 header must be honored (~now+5s), not the 30s default.
	rl := p.GetNextCheckTime()
	assert.False(t, rl.IsZero())
	assert.True(t, rl.After(time.Now().Add(3*time.Second)), "should honor Retry-After ~5s")
	assert.True(t, rl.Before(time.Now().Add(8*time.Second)), "should not fall back to the 30s default")
}

// failedRequest asserts that p failed a request: it's still online, since only
// a healthcheck takes a provider offline, and its healthcheck is to run now.
func failedRequest(t *testing.T, p *core.Provider) {
	t.Helper()
	assert.True(t, p.IsOnline(), "only a healthcheck takes a provider offline")
	assert.True(t, p.GetNextCheckTime().IsZero(), "nothing may put off the healthcheck")
	select {
	case <-p.CheckRequested():
	default:
		t.Errorf("no healthcheck of %s requested", p.Name)
	}
}

// pausedFor asserts that a rate limit paused p for d: it's still online, and
// isn't healthchecked over it.
func pausedFor(t *testing.T, p *core.Provider, d time.Duration) {
	t.Helper()
	assert.True(t, p.IsOnline(), "only a healthcheck takes a provider offline")
	assert.InDelta(t, d.Seconds(), time.Until(p.PausedUntil()).Seconds(), 1)
	select {
	case <-p.CheckRequested():
		t.Errorf("healthcheck of %s requested", p.Name)
	default:
	}
}

// TestRequestFailed_RateLimit: a rate limit pauses the provider for as long as
// it asks, and a shorter one meanwhile doesn't cut that short.
func TestRequestFailed_RateLimit(t *testing.T) {
	p := rlProvider()
	p.RequestFailed(&rpc.ErrorRateLimited{})
	assert.True(t, p.PausedUntil().IsZero(), "already offline")

	p.MarkHealthy(0)
	p.RequestFailed(&rpc.ErrorRateLimited{})
	pausedFor(t, p, core.DefaultRateLimitPause)
	p.RequestFailed(&rpc.ErrorRateLimited{RetryAfter: time.Minute})
	pausedFor(t, p, time.Minute)
	p.RequestFailed(&rpc.ErrorRateLimited{})
	pausedFor(t, p, time.Minute)

	// Having been offline and passed a healthcheck since, it's usable again.
	p.MarkUnhealthy(assert.AnError)
	p.MarkHealthy(0)
	assert.True(t, p.PausedUntil().IsZero())
}

// TestInOrder: online providers by priority, but paused ones last, until their
// pause is over.
func TestInOrder(t *testing.T) {
	ep := &core.Endpoint{Name: "test"}
	for _, name := range []string{"a", "b", "c", "offline"} {
		p := &core.Provider{Name: name, Endpoint: ep}
		if name != "offline" {
			p.MarkHealthy(0)
		}
		ep.Providers = append(ep.Providers, p)
	}
	order := func() (names []string) {
		for _, p := range ep.InOrder() {
			names = append(names, p.Name)
		}
		return names
	}
	assert.Equal(t, []string{"a", "b", "c"}, order())

	ep.Providers[1].RequestFailed(&rpc.ErrorRateLimited{RetryAfter: time.Minute})
	assert.Equal(t, []string{"a", "c", "b"}, order())

	ep.Providers[0].RequestFailed(&rpc.ErrorRateLimited{RetryAfter: 50 * time.Millisecond})
	assert.Equal(t, []string{"c", "a", "b"}, order(), "paused providers keep their priority")
	time.Sleep(60 * time.Millisecond)
	assert.Equal(t, []string{"a", "c", "b"}, order())
}

// TestRequestFailed: failed requests ask for one healthcheck between them, and
// those of a provider that's already offline for none.
func TestRequestFailed(t *testing.T) {
	p := rlProvider()
	p.MarkHealthy(0)
	for range 10 {
		p.RequestFailed(assert.AnError)
	}
	failedRequest(t, p)

	noneRequested := func() {
		t.Helper()
		select {
		case <-p.CheckRequested():
			t.Error("another healthcheck requested")
		default:
		}
	}
	noneRequested()

	p.MarkUnhealthy(assert.AnError)
	p.RequestFailed(assert.AnError)
	noneRequested()
}

// TestSlowProvider tests connecting to a provider that is slow to respond
func TestSlowProvider(t *testing.T) {
	// Setup a test server that is slow to respond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Sleep to simulate a slow response
		time.Sleep(time.Second)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	defer server.Close()

	// Setup a fast server as an alternative
	fastServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	defer fastServer.Close()

	// Create a provider with both slow and fast endpoints
	provider := &core.Endpoint{
		ChainID: "1",
		Kind:    "eth",
		Providers: []*core.Provider{
			{
				Name:    "slow-provider",
				Http:    server.URL,
				Timeout: time.Second / 2,
			},
			{
				Name: "fast-provider",
				Http: fastServer.URL,
			},
		},
	}
	for _, p := range provider.Providers {
		p.Endpoint = provider
		p.MarkHealthy(0)
	}

	// Attempt to proxy a request - it should use the fast provider because the first one is too slow
	w := proxyHTTP(provider, ethBlockReq)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "fast-provider", w.Header().Get("X-Provider"))
	failedRequest(t, provider.Providers[0])
}

// TestNonRespondingProvider tests connecting to a provider that is not responding
func TestNonRespondingProvider(t *testing.T) {
	// Setup a URL that doesn't exist/respond
	nonRespondingURL := "http://non-existing-provider:9999"

	// Create a provider with a non-responding endpoint and a working endpoint
	workingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	defer workingServer.Close()

	provider := &core.Endpoint{
		ChainID: "1",
		Kind:    "eth",
		Providers: []*core.Provider{
			{
				Name: "non-responding-provider",
				Http: nonRespondingURL,
			},
			{
				Name: "working-provider",
				Http: workingServer.URL,
			},
		},
	}
	for _, p := range provider.Providers {
		p.Endpoint = provider
		p.MarkHealthy(0)
	}

	// Attempt to use the non-responding provider first
	w := proxyHTTP(provider, ethBlockReq)

	// Verify we got a response from the working provider
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "working-provider", w.Header().Get("X-Provider"))

	failedRequest(t, provider.Providers[0])
}

// Helper function to run all tests as a group
func TestProviders(t *testing.T) {
	t.Run("InvalidChainID", TestInvalidChainID)
	t.Run("RateLimitWithRetryAfter", TestRateLimitWithRetryAfter)
	t.Run("SlowProvider", TestSlowProvider)
	t.Run("NonRespondingProvider", TestNonRespondingProvider)
}

// rlProvider returns a standalone provider wired to an endpoint, for unit tests
// that don't need a server.
func rlProvider() *core.Provider {
	p := &core.Provider{Name: "p"}
	p.Endpoint = &core.Endpoint{Name: "test", Providers: []*core.Provider{p}}
	return p
}

// retryAfter returns how long a rate limit error asks us to back off.
func retryAfter(t *testing.T, err error) time.Duration {
	t.Helper()
	var rl *rpc.ErrorRateLimited
	if !assert.ErrorAs(t, err, &rl) {
		return 0
	}
	return rl.RetryAfter
}

// TestHandleTooManyRequests_RetryAfter verifies the Retry-After header is honored.
func TestHandleTooManyRequests_RetryAfter(t *testing.T) {
	p := rlProvider()

	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set("Retry-After", "5")
	assert.Equal(t, 5*time.Second, retryAfter(t, p.HandleTooManyRequests(resp)))
}

// TestHandleTooManyRequests_NoRetryAfter: how long is left to what was rate
// limited, a request or a healthcheck.
func TestHandleTooManyRequests_NoRetryAfter(t *testing.T) {
	p := rlProvider()
	err := p.HandleTooManyRequests(&http.Response{Header: http.Header{}})
	assert.Zero(t, retryAfter(t, err))

	p.MarkHealthy(0)
	p.RequestFailed(err)
	pausedFor(t, p, core.DefaultRateLimitPause)
	p.MarkUnhealthy(err)
	assert.InDelta(t, core.DefaultRateLimitBackoff.Seconds(), time.Until(p.GetNextCheckTime()).Seconds(), 1)
}

// TestHandleTooManyRequests_PaymentRequired: a used up quota gets the longer
// backoff, unless the provider says for how long.
func TestHandleTooManyRequests_PaymentRequired(t *testing.T) {
	p := rlProvider()
	resp := &http.Response{StatusCode: http.StatusPaymentRequired, Header: http.Header{}}
	assert.Equal(t, core.DefaultRateLimitBackoff, retryAfter(t, p.HandleTooManyRequests(resp)))
	resp.Header.Set("Retry-After", "5")
	assert.Equal(t, 5*time.Second, retryAfter(t, p.HandleTooManyRequests(resp)))
}

// TestHandleTooManyRequests_InvalidRetryAfter is like none.
func TestHandleTooManyRequests_InvalidRetryAfter(t *testing.T) {
	p := rlProvider()

	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set("Retry-After", "not-a-number")
	assert.Zero(t, retryAfter(t, p.HandleTooManyRequests(resp)))
}

// TestHandleTooManyRequests_NilResponse covers the in-band/websocket case where
// there's no HTTP response to read a Retry-After from.
func TestHandleTooManyRequests_NilResponse(t *testing.T) {
	p := rlProvider()
	assert.Zero(t, retryAfter(t, p.HandleTooManyRequests(nil)))
}

// TestProviderLifecycle covers the online/offline transitions and attempt counter.
func TestProviderLifecycle(t *testing.T) {
	p := rlProvider()

	assert.False(t, p.IsOnline())

	p.MarkHealthy(0)
	assert.True(t, p.IsOnline())
	assert.Equal(t, 0, p.GetCurrentConnectionAttempts())
	assert.True(t, p.RateLimitedUntil.IsZero())

	// online -> offline: the transition itself does not bump the attempt counter.
	p.MarkUnhealthy(assert.AnError)
	assert.False(t, p.IsOnline())
	assert.Equal(t, 0, p.GetCurrentConnectionAttempts())

	// further failures while already offline increment attempts.
	p.MarkUnhealthy(assert.AnError)
	p.MarkUnhealthy(assert.AnError)
	assert.Equal(t, 2, p.GetCurrentConnectionAttempts())

	// recovery clears the attempt counter and any rate-limit window.
	p.MarkUnhealthy(p.HandleTooManyRequests(nil))
	assert.False(t, p.RateLimitedUntil.IsZero())
	p.MarkHealthy(0)
	assert.True(t, p.IsOnline())
	assert.Equal(t, 0, p.GetCurrentConnectionAttempts())
	assert.True(t, p.RateLimitedUntil.IsZero())
}

// TestRateLimit429Failover verifies a request a provider answers with a 429 fails
// over to another.
func TestRateLimit429Failover(t *testing.T) {
	rateLimited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer rateLimited.Close()

	healthy := rpctest.NewServer(map[string]any{"eth_blockNumber": "0x1"}, nil)
	defer healthy.Close()

	endpoint := &core.Endpoint{
		ChainID: "1",
		Kind:    core.KindEth,
		Providers: []*core.Provider{
			{Name: "rate-limited", Http: rateLimited.URL},
			{Name: "healthy", Http: healthy.URL},
		},
	}
	for _, p := range endpoint.Providers {
		p.Endpoint = endpoint
		p.MarkHealthy(0)
	}

	w := proxyHTTP(endpoint, ethBlockReq)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "healthy", w.Header().Get("X-Provider"))

	pausedFor(t, endpoint.Providers[0], 5*time.Second)
}

// TestProviderConcurrentAccess hammers the provider state mutators and readers
// from many goroutines so `go test -race` proves the locking is sound. It mirrors
// production: the healthcheck Worker flips state while request goroutines read it.
func TestProviderConcurrentAccess(t *testing.T) {
	p := rlProvider()

	const goroutines = 16
	const iterations = 200

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				switch (g + i) % 5 {
				case 0:
					p.MarkHealthy(time.Millisecond)
				case 1:
					p.MarkUnhealthy(assert.AnError)
				case 2:
					p.RequestFailed(p.HandleTooManyRequests(nil))
					p.WsFailed(assert.AnError)
					_ = p.LastWsFailure()
					_ = p.CheckRequested()
				case 3:
					_ = p.IsOnline()
					_ = p.GetLastStateChange()
				case 4:
					_ = p.GetNextCheckTime()
					_ = p.GetCurrentConnectionAttempts()
				}
			}
		}(g)
	}

	wg.Wait()
}

// TestSupportsMethod verifies per-provider unsupported-method tracking and its
// TTL-based re-probe.
func TestSupportsMethod(t *testing.T) {
	p := rlProvider()

	// Unknown methods are supported by default.
	assert.True(t, p.SupportsMethod("eth_getLogs"))

	// A flagged method is skipped.
	p.MarkMethodUnsupported("eth_getLogs")
	assert.False(t, p.SupportsMethod("eth_getLogs"))
	// Other methods are unaffected.
	assert.True(t, p.SupportsMethod("eth_blockNumber"))

	// An empty method is a no-op.
	p.MarkMethodUnsupported("")
	assert.True(t, p.SupportsMethod(""))
}

// TestSupportsMethod_TTLReprobe verifies a flag older than the TTL is cleared and
// the method is re-probed.
func TestSupportsMethod_TTLReprobe(t *testing.T) {
	old := core.DefaultUnsupportedMethodTTL
	core.DefaultUnsupportedMethodTTL = 20 * time.Millisecond
	t.Cleanup(func() { core.DefaultUnsupportedMethodTTL = old })

	p := rlProvider()
	p.MarkMethodUnsupported("eth_getLogs")
	assert.False(t, p.SupportsMethod("eth_getLogs"))

	assert.Eventually(t, func() bool { return p.SupportsMethod("eth_getLogs") },
		time.Second, 5*time.Millisecond, "flag should expire and re-probe")
}
