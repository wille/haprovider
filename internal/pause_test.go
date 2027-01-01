package internal

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/wille/haprovider/internal/core"
	"github.com/wille/haprovider/internal/rpc"
	"github.com/wille/haprovider/internal/rpctest"
)

// limitedUpstream is a mock provider that answers eth_blockNumber, or a 429
// while limited is set.
type limitedUpstream struct {
	*httptest.Server
	limited atomic.Bool
	hits    atomic.Int32
}

func newLimitedUpstream(t *testing.T) *limitedUpstream {
	inner := rpctest.NewServer(map[string]any{"eth_blockNumber": "0x10"}, nil)
	t.Cleanup(inner.Close)

	u := &limitedUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.hits.Add(1)
		if u.limited.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

// pause has p rate limit a request.
func pause(p *core.Provider) {
	p.RequestFailed(&rpc.ErrorRateLimited{RetryAfter: time.Minute})
}

// TestPause_OthersFirst: once a provider rate limits a request, the next ones go
// straight to the others.
func TestPause_OthersFirst(t *testing.T) {
	a, b := newLimitedUpstream(t), newLimitedUpstream(t)
	ep := &core.Endpoint{Name: "test", ChainID: "1", Kind: core.KindEth}
	ep.Providers = []*core.Provider{
		{Name: "a", Http: a.URL, Endpoint: ep},
		{Name: "b", Http: b.URL, Endpoint: ep},
	}
	for _, p := range ep.Providers {
		p.MarkHealthy(0)
	}
	a.limited.Store(true)

	for range 3 {
		w := doRPC(ep, blockNumberReq)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "b", w.Header().Get("X-Provider"))
	}
	assert.EqualValues(t, 1, a.hits.Load(), "a said to stop")
	pausedFor(t, ep.Providers[0], core.DefaultRateLimitPause)
}

// TestPause_LastResort: a paused provider still gets the requests no other can
// take.
func TestPause_LastResort(t *testing.T) {
	for _, others := range []string{"none", "offline", "failing"} {
		t.Run(others, func(t *testing.T) {
			u := newLimitedUpstream(t)
			ep := &core.Endpoint{Name: "test", ChainID: "1", Kind: core.KindEth}
			p := &core.Provider{Name: "p", Http: u.URL, Endpoint: ep}
			p.MarkHealthy(0)
			ep.Providers = []*core.Provider{p}
			if others != "none" {
				other := &core.Provider{Name: "other", Http: "http://127.0.0.1:1", Endpoint: ep}
				if others == "failing" {
					other.MarkHealthy(0)
				}
				ep.Providers = append(ep.Providers, other)
			}
			pause(p)

			w := doRPC(ep, blockNumberReq)
			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, "p", w.Header().Get("X-Provider"))
		})
	}
}

// TestPause_SecondOpinion: with two providers, reads are still cross-checked
// while either is paused.
func TestPause_SecondOpinion(t *testing.T) {
	for i := range 2 {
		ep, us := verifyEndpoint(t, balance("0x1"), balance("0x2"))
		pause(ep.Providers[i])

		assertDisagree(t, doRPC(ep, getBalanceReq))
		for _, u := range us {
			assert.NotEmpty(t, u.Methods())
		}
	}

	// With three, the paused one is spared, and the others asked once each.
	for i := range 3 {
		ep, us := verifyEndpoint(t, balance("0x1"), balance("0x1"), balance("0x1"))
		pause(ep.Providers[i])
		assertResult(t, doRPC(ep, getBalanceReq), `"0x1"`)
		for j, u := range us {
			if j == i {
				assert.Empty(t, u.Methods())
			} else {
				assert.Len(t, u.Methods(), 1)
			}
		}
	}
}

// TestPause_Broadcast: transactions still go to every provider.
func TestPause_Broadcast(t *testing.T) {
	a := newRecordingUpstream(t, sendRaw(txHash))
	b := newRecordingUpstream(t, sendRaw(txHash))
	ep := broadcastEndpoint(a, b)
	pause(ep.Providers[0])

	assertResult(t, doRPC(ep, sendRawTxReq), `"`+txHash+`"`)
	eventuallySent(t, a, b)
}

// TestTooManyResults: a query a provider finds too large goes to the next one,
// and doesn't pause the provider or have it healthchecked. If none takes it, the
// client gets the provider's error, which tells it what to do.
func TestTooManyResults(t *testing.T) {
	tooMany := map[string]any{"eth_getLogs": rpctest.RPCError{Code: -32005, Message: "query returned more than 10000 results. Try with this block range [0x1, 0x2]."}}

	ep, a, _ := twoProviderEndpoint(t, tooMany, map[string]any{"eth_getLogs": []any{"0xlog"}})
	w := doRPC(ep, getLogsReq)
	assert.Equal(t, "b", w.Header().Get("X-Provider"))
	assertResult(t, w, `["0xlog"]`)
	assert.True(t, a.PausedUntil().IsZero())

	ep, a, b := twoProviderEndpoint(t, tooMany, tooMany)
	assert.Contains(t, doRPC(ep, getLogsReq).Body.String(), "Try with this block range")
	for _, p := range []*core.Provider{a, b} {
		assert.True(t, p.PausedUntil().IsZero())
		select {
		case <-p.CheckRequested():
			t.Errorf("healthcheck of %s requested", p.Name)
		default:
		}
	}
}

// TestSolanaNodeUnhealthy: Solana's -32005 isn't a rate limit but a node saying
// it's behind, so it's healthchecked now.
func TestSolanaNodeUnhealthy(t *testing.T) {
	ep, p := handlerEndpoint(t, map[string]any{
		"getBalance": rpctest.RPCError{Code: -32005, Message: "Node is behind by 200 slots"},
	})
	ep.Kind, ep.ChainID = core.KindSolana, "mainnet"

	w := doRPC(ep, `{"jsonrpc":"2.0","id":1,"method":"getBalance","params":["x"]}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	failedRequest(t, p)
	assert.True(t, p.PausedUntil().IsZero())
}
