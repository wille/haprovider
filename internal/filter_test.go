package internal

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/wille/haprovider/internal/core"
	"github.com/wille/haprovider/internal/rpc"
)

// btcEndpoint builds a Bitcoin endpoint backed by a mock upstream that counts how
// many requests actually reach it and echoes each request id with a fixed result.
func btcEndpoint(t *testing.T) (*core.Endpoint, *atomic.Int64) {
	var hits atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		batch, err := rpc.DecodeBatchRequest(b)
		if err != nil || len(batch.Requests) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		resps := make([]*rpc.Response, 0, len(batch.Requests))
		for _, req := range batch.Requests {
			resps = append(resps, &rpc.Response{Version: "2.0", ID: req.ID, Result: []byte(`"0xok"`)})
		}
		out, _ := rpc.SerializeBatchResponse(&rpc.BatchResponse{Responses: resps, IsBatch: batch.IsBatch})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)

	ep := &core.Endpoint{Name: "btc", Kind: core.KindBTC}
	p := &core.Provider{Name: "p", Http: srv.URL, Endpoint: ep}
	ep.Providers = []*core.Provider{p}
	p.MarkHealthy(0)
	return ep, &hits
}

// TestBTCMethodFilter_Rejected: a non-blockchain Bitcoin RPC is rejected with a
// JSON-RPC error and never reaches the upstream.
func TestBTCMethodFilter_Rejected(t *testing.T) {
	ep, hits := btcEndpoint(t)

	w := doRPC(ep, `{"jsonrpc":"2.0","id":1,"method":"getwalletinfo","params":[]}`)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "method not allowed")
	assert.Equal(t, int64(0), hits.Load(), "disallowed method must not reach the upstream")
}

// TestBTCMethodFilter_Allowed: an allowlisted blockchain RPC is forwarded.
func TestBTCMethodFilter_Allowed(t *testing.T) {
	ep, hits := btcEndpoint(t)

	w := doRPC(ep, `{"jsonrpc":"2.0","id":1,"method":"getblock","params":["0xhash"]}`)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "0xok")
	assert.Equal(t, int64(1), hits.Load(), "allowed method should be forwarded")
}

// TestBTCMethodFilter_BatchRejected: a batch containing any disallowed method is
// rejected in full without reaching the upstream.
func TestBTCMethodFilter_BatchRejected(t *testing.T) {
	ep, hits := btcEndpoint(t)

	body := `[{"jsonrpc":"2.0","id":1,"method":"getblock","params":["0xh"]},` +
		`{"jsonrpc":"2.0","id":2,"method":"stop","params":[]}]`
	w := doRPC(ep, body)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "method not allowed")
	assert.Equal(t, int64(0), hits.Load(), "a batch with a disallowed method must not reach the upstream")
}

// TestAllowedMethods: with allowed_methods, only the methods listed reach a
// provider. A batch with any other method is rejected in full.
func TestAllowedMethods(t *testing.T) {
	ep, hits := btcEndpoint(t)
	ep.Kind = core.KindEth
	ep.AllowedMethods = []string{"eth_call", "eth_getBalance"}

	for _, tc := range []struct {
		name, body string
		allowed    bool
	}{
		{"listed", `{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":[]}`, true},
		{"not listed", `{"jsonrpc":"2.0","id":1,"method":"txpool_content","params":[]}`, false},
		{"another case", `{"jsonrpc":"2.0","id":1,"method":"ETH_CALL","params":[]}`, false},
		{"no method", `{"jsonrpc":"2.0","id":1,"params":[]}`, false},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[]},{"jsonrpc":"2.0","id":2,"method":"eth_getBalance","params":[]}]`, true},
		{"batch with one not listed", `[{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[]},{"jsonrpc":"2.0","id":2,"method":"debug_traceCall","params":[]}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			w := doRPC(ep, tc.body)

			assert.Equal(t, http.StatusOK, w.Code)
			if tc.allowed {
				assert.Contains(t, w.Body.String(), "0xok")
				assert.Equal(t, int64(1), hits.Load(), "allowed methods should be forwarded")
			} else {
				assert.Contains(t, w.Body.String(), "method not allowed")
				assert.Equal(t, int64(0), hits.Load(), "a disallowed method must not reach the upstream")
			}
		})
	}
}

// TestAllowedMethods_Unset: without allowed_methods every method is forwarded.
func TestAllowedMethods_Unset(t *testing.T) {
	ep, hits := btcEndpoint(t)
	ep.Kind = core.KindEth

	w := doRPC(ep, `{"jsonrpc":"2.0","id":1,"method":"debug_traceCall","params":[]}`)

	assert.Contains(t, w.Body.String(), "0xok")
	assert.Equal(t, int64(1), hits.Load())
}

// TestAllowedMethods_ChainFilter: allowed_methods narrows the chain's own
// allowlist and can't widen it.
func TestAllowedMethods_ChainFilter(t *testing.T) {
	ep, hits := btcEndpoint(t)
	ep.AllowedMethods = []string{"getblock", "getwalletinfo"}

	for _, method := range []string{"getwalletinfo", "getblockcount"} {
		w := doRPC(ep, `{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":[]}`)
		assert.Contains(t, w.Body.String(), "method not allowed: "+method)
	}
	assert.Equal(t, int64(0), hits.Load())

	w := doRPC(ep, `{"jsonrpc":"2.0","id":1,"method":"getblock","params":["0xhash"]}`)
	assert.Contains(t, w.Body.String(), "0xok")
}

// TestAllowedMethods_HTTPAPI: allowed_methods covers TRON's HTTP API too, by
// path, so it can't be used to get around the list.
func TestAllowedMethods_HTTPAPI(t *testing.T) {
	var hits atomic.Int64
	ep, _ := tronAPIEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{}`))
	})
	ep.AllowedMethods = []string{"eth_call", "wallet/getnowblock"}

	assert.Equal(t, http.StatusNotFound, doAPI(ep, http.MethodPost, "/tron/wallet/listnodes").Code)
	assert.Equal(t, http.StatusNotFound, doAPI(ep, http.MethodPost, "/tron/eth_call").Code)
	assert.Equal(t, int64(0), hits.Load())

	assert.Equal(t, http.StatusOK, doAPI(ep, http.MethodPost, "/tron/wallet/getnowblock").Code)
	assert.Equal(t, int64(1), hits.Load())
}
