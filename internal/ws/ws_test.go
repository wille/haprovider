package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	servertiming "github.com/mitchellh/go-server-timing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wille/haprovider/internal/core"
	"github.com/wille/haprovider/internal/rpc"
	"github.com/wille/haprovider/internal/rpctest"
)

// wsScheme rewrites an http(s):// test server URL to ws(s)://.
func wsScheme(httpURL string) string {
	return "ws" + strings.TrimPrefix(httpURL, "http")
}

func healthyWSMethods() map[string]any {
	return map[string]any{
		"web3_clientVersion": "geth/test",
		"eth_chainId":        "0x1",
		"eth_blockNumber":    "0x10",
	}
}

// wsProvider creates a provider backed by a mock WebSocket upstream returning
// methods. statusOnUpgrade controls the upstream handshake status (use
// http.StatusSwitchingProtocols for a normal upgrade, http.StatusTooManyRequests
// to simulate a 429 on the handshake).
func wsProvider(t *testing.T, name string, methods map[string]any, statusOnUpgrade int) *core.Provider {
	up := rpctest.NewWSServer(methods, statusOnUpgrade)
	t.Cleanup(up.Close)
	return &core.Provider{Name: name, Ws: wsScheme(up.URL)}
}

// wsEndpoint wires the given providers into an eth endpoint and marks them online.
func wsEndpoint(t *testing.T, providers ...*core.Provider) *core.Endpoint {
	ep := &core.Endpoint{Name: "test", ChainID: "1", Kind: core.KindEth, Providers: providers}
	for _, p := range providers {
		p.Endpoint = ep
		p.MarkHealthy(0)
	}
	return ep
}

// proxyURL fronts IncomingWebsocketHandler with an httptest server and returns
// its ws:// URL.
func proxyURL(t *testing.T, ep *core.Endpoint) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		IncomingWebsocketHandler(r.Context(), ep, w, r, &servertiming.Header{})
	}))
	t.Cleanup(srv.Close)
	return wsScheme(srv.URL)
}

// dial connects to the proxy as a websocket client with a read deadline so a
// missing message surfaces as a failure rather than a hang.
func dial(t *testing.T, url string) (*websocket.Conn, *http.Response) {
	c, resp, err := websocket.DefaultDialer.Dial(url, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	return c, resp
}

func sendRPC(t *testing.T, c *websocket.Conn, id, method string) {
	data, err := rpc.SerializeRequest(rpc.NewRequest(id, method, nil))
	require.NoError(t, err)
	require.NoError(t, c.WriteMessage(websocket.TextMessage, data))
}

func readRPC(t *testing.T, c *websocket.Conn) *rpc.Response {
	_, msg, err := c.ReadMessage()
	require.NoError(t, err)
	res, err := rpc.DecodeResponse(msg)
	require.NoError(t, err)
	return res
}

// resultString decodes a response's string result (Result is raw JSON).
func resultString(t *testing.T, res *rpc.Response) string {
	v, err := rpc.DecodeResult[string](res)
	require.NoError(t, err)
	return *v
}

// readUntilClose drains data frames until the peer closes, returning the close
// error and any data messages seen first.
func readUntilClose(c *websocket.Conn) ([][]byte, error) {
	var msgs [][]byte
	for {
		_, msg, err := c.ReadMessage()
		if err != nil {
			return msgs, err
		}
		msgs = append(msgs, msg)
	}
}

// failedRequest asserts that p failed a request: it's still online, since only
// a healthcheck takes a provider offline, and its healthcheck is to run now.
func failedRequest(t *testing.T, p *core.Provider) {
	t.Helper()
	select {
	case <-p.CheckRequested():
	case <-time.After(time.Second):
		t.Errorf("no healthcheck of %s requested", p.Name)
	}
	assert.True(t, p.IsOnline(), "only a healthcheck takes a provider offline")
	assert.True(t, p.GetNextCheckTime().IsZero(), "nothing may put off the healthcheck")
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

// TestIncomingWebsocketHandler_Success: a client request is proxied to the
// upstream and the response (with the echoed id) comes back; the provider stays
// online and X-Provider is set on the handshake response.
func TestIncomingWebsocketHandler_Success(t *testing.T) {
	p := wsProvider(t, "p", healthyWSMethods(), http.StatusSwitchingProtocols)
	ep := wsEndpoint(t, p)

	c, resp := dial(t, proxyURL(t, ep))
	assert.Equal(t, "p", resp.Header.Get("X-Provider"), "X-Provider should be set on the handshake response")

	sendRPC(t, c, "1", "eth_blockNumber")
	res := readRPC(t, c)

	assert.Equal(t, "1", res.GetID())
	assert.Equal(t, "0x10", resultString(t, res))
	assert.False(t, res.IsError())
	assert.True(t, p.IsOnline())
}

// TestIncomingWebsocketHandler_ProviderError: an in-band error that may mean the
// provider is down is forwarded to the client, and the connection stays open:
// it's up to the provider's healthcheck.
func TestIncomingWebsocketHandler_ProviderError(t *testing.T) {
	for name, code := range map[string]int{"rate limit": -32005, "internal error": -32603} {
		t.Run(name, func(t *testing.T) {
			methods := healthyWSMethods()
			methods["eth_getLogs"] = rpctest.RPCError{Code: code, Message: "boom"}
			p := wsProvider(t, "p", methods, http.StatusSwitchingProtocols)
			c, _ := dial(t, proxyURL(t, wsEndpoint(t, p)))

			sendRPC(t, c, "1", "eth_getLogs")
			res := readRPC(t, c)
			assert.Equal(t, "1", res.GetID())
			got, _ := res.GetError()
			assert.Equal(t, code, got)
			if name == "rate limit" {
				pausedFor(t, p, core.DefaultRateLimitPause)
			} else {
				failedRequest(t, p)
			}

			sendRPC(t, c, "2", "eth_blockNumber")
			assert.Equal(t, "0x10", resultString(t, readRPC(t, c)))
		})
	}
}

// TestIncomingWebsocketHandler_MethodNotSupported: an in-band "method not
// supported" (-32604) is forwarded to the client and flags the method on the
// provider, without marking the provider unhealthy or closing the connection.
func TestIncomingWebsocketHandler_MethodNotSupported(t *testing.T) {
	methods := healthyWSMethods()
	methods["eth_getLogs"] = rpctest.RPCError{Code: -32604, Message: "this request method is not supported"}
	p := wsProvider(t, "p", methods, http.StatusSwitchingProtocols)
	ep := wsEndpoint(t, p)

	c, _ := dial(t, proxyURL(t, ep))
	sendRPC(t, c, "1", "eth_getLogs")

	res := readRPC(t, c)
	assert.Equal(t, "1", res.GetID())
	assert.True(t, res.IsError(), "the unsupported-method error is forwarded to the client")

	assert.Eventually(t, func() bool { return !p.SupportsMethod("eth_getLogs") },
		time.Second, 10*time.Millisecond, "provider should be flagged as not supporting the method")
	assert.True(t, p.IsOnline(), "provider must stay online on an unsupported method")

	// The connection stays usable for other methods.
	sendRPC(t, c, "2", "eth_blockNumber")
	res = readRPC(t, c)
	assert.Equal(t, "0x10", resultString(t, res))
	assert.True(t, p.IsOnline())
}

// TestIncomingWebsocketHandler_DialFailover: when the first provider rejects the
// handshake, the proxy fails over to the next healthy provider and serves the
// client through it.
func TestIncomingWebsocketHandler_DialFailover(t *testing.T) {
	// The first provider rejects the handshake with a 429.
	bad := wsProvider(t, "bad", healthyWSMethods(), http.StatusTooManyRequests)
	good := wsProvider(t, "good", healthyWSMethods(), http.StatusSwitchingProtocols)
	ep := wsEndpoint(t, bad, good)

	c, resp := dial(t, proxyURL(t, ep))
	assert.Equal(t, "good", resp.Header.Get("X-Provider"), "should fail over to the healthy provider")

	sendRPC(t, c, "1", "eth_blockNumber")
	res := readRPC(t, c)
	assert.Equal(t, "0x10", resultString(t, res))

	pausedFor(t, bad, core.DefaultRateLimitPause)
	assert.WithinDuration(t, time.Now(), bad.LastWsFailure(), time.Minute)
	assert.True(t, good.LastWsFailure().IsZero())

	// While it's paused, connections go straight to the other.
	assert.Equal(t, []*core.Provider{good, bad}, ep.InOrder())
	failed := bad.LastWsFailure()
	_, resp = dial(t, proxyURL(t, ep))
	assert.Equal(t, "good", resp.Header.Get("X-Provider"))
	assert.Equal(t, failed, bad.LastWsFailure(), "bad was tried again")
}

// TestIncomingWebsocketHandler_NoProviders: with no usable providers the
// handshake is rejected with 503 before the upgrade.
func TestIncomingWebsocketHandler_NoProviders(t *testing.T) {
	p := wsProvider(t, "p", healthyWSMethods(), http.StatusSwitchingProtocols)
	ep := wsEndpoint(t, p)
	p.MarkUnhealthy(assert.AnError) // take the only provider offline

	_, resp, err := websocket.DefaultDialer.Dial(proxyURL(t, ep), nil)
	assert.ErrorIs(t, err, websocket.ErrBadHandshake)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

// TestIncomingWebsocketHandler_DialFailed: when the only provider rejects the
// handshake, so does haprovider.
func TestIncomingWebsocketHandler_DialFailed(t *testing.T) {
	p := wsProvider(t, "p", healthyWSMethods(), http.StatusTooManyRequests)
	ep := wsEndpoint(t, p)

	_, resp, err := websocket.DefaultDialer.Dial(proxyURL(t, ep), nil)
	assert.ErrorIs(t, err, websocket.ErrBadHandshake)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	pausedFor(t, p, core.DefaultRateLimitPause)
}

// TestIncomingWebsocketHandler_BatchSplit: a batch request is split into
// individual upstream requests; the client receives one response per item.
func TestIncomingWebsocketHandler_BatchSplit(t *testing.T) {
	p := wsProvider(t, "p", healthyWSMethods(), http.StatusSwitchingProtocols)
	ep := wsEndpoint(t, p)

	c, _ := dial(t, proxyURL(t, ep))

	batch := `[{"jsonrpc":"2.0","id":"1","method":"eth_blockNumber","params":[]},` +
		`{"jsonrpc":"2.0","id":"2","method":"eth_chainId","params":[]}]`
	require.NoError(t, c.WriteMessage(websocket.TextMessage, []byte(batch)))

	got := map[string]string{}
	for i := 0; i < 2; i++ {
		res := readRPC(t, c)
		got[res.GetID()] = resultString(t, res)
	}
	assert.Equal(t, map[string]string{"1": "0x10", "2": "0x1"}, got)
}

// TestIncomingWebsocketHandler_BadRequestsDropped: a client that floods invalid
// requests is dropped with CloseUnsupportedData.
func TestIncomingWebsocketHandler_BadRequestsDropped(t *testing.T) {
	p := wsProvider(t, "p", healthyWSMethods(), http.StatusSwitchingProtocols)
	ep := wsEndpoint(t, p)

	c, _ := dial(t, proxyURL(t, ep))

	// >10 consecutive bad requests trips the drop guard (ws.go badRequests > 10).
	for i := 0; i < 15; i++ {
		if err := c.WriteMessage(websocket.TextMessage, []byte("not json")); err != nil {
			break
		}
	}

	// The client must be dropped. When we get a clean close frame it should carry
	// CloseUnsupportedData; under load the frame can race the connection teardown,
	// so a non-close read error still confirms the drop.
	_, err := readUntilClose(c)
	require.Error(t, err)
	if ce, ok := err.(*websocket.CloseError); ok {
		assert.Equal(t, websocket.CloseUnsupportedData, ce.Code, "unexpected close code")
	}
}

// TestIncomingWebsocketHandler_ForwardedForUpstream: with AddXForwardedHeaders
// the client's forwarded chain is sent upstream on the dial handshake.
func TestIncomingWebsocketHandler_ForwardedForUpstream(t *testing.T) {
	gotXFF := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case gotXFF <- r.Header.Get("X-Forwarded-For"):
		default:
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(up.Close)

	ep := &core.Endpoint{Name: "test", ChainID: "1", Kind: core.KindEth, AddXForwardedHeaders: true}
	p := &core.Provider{Name: "p", Ws: wsScheme(up.URL), Endpoint: ep}
	ep.Providers = []*core.Provider{p}
	p.MarkHealthy(0)

	c, _, err := websocket.DefaultDialer.Dial(proxyURL(t, ep), http.Header{"X-Forwarded-For": {"10.1.2.3"}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	select {
	case xff := <-gotXFF:
		assert.True(t, strings.HasPrefix(xff, "10.1.2.3,"),
			"upstream handshake should carry the forwarded chain, got %q", xff)
	case <-time.After(2 * time.Second):
		t.Fatal("upstream never received the handshake")
	}
}

// TestIncomingWebsocketHandler_UpstreamResponseTooLarge: an upstream message
// larger than the endpoint's max_response_size tears down the connection rather
// than buffering unbounded data.
func TestIncomingWebsocketHandler_UpstreamResponseTooLarge(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			// Reply with a frame far larger than the endpoint's cap.
			_ = conn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("a", 50_000)))
		}
	}))
	t.Cleanup(up.Close)

	limit := int64(1000)
	ep := &core.Endpoint{Name: "test", ChainID: "1", Kind: core.KindEth, MaxResponseSize: &limit}
	p := &core.Provider{Name: "p", Ws: wsScheme(up.URL), Endpoint: ep}
	ep.Providers = []*core.Provider{p}
	p.MarkHealthy(0)

	c, _ := dial(t, proxyURL(t, ep))
	sendRPC(t, c, "1", "eth_blockNumber")

	_, err := readUntilClose(c)
	assert.True(t, websocket.IsCloseError(err, websocket.CloseTryAgainLater), "got: %v", err)
}

// TestClient_CloseConcurrent verifies Close is idempotent and never blocks when
// called repeatedly and concurrently from multiple goroutines, even though the
// writePump consumes only a single close frame. Run under -race, it also covers
// the concurrent writes to the closed flag. Before the fix, the second send on
// the unbuffered close channel would block forever and leak the goroutine.
func TestClient_CloseConcurrent(t *testing.T) {
	// A real connected websocket pair so NewClient's read/write pumps run.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.DefaultDialer.Dial(wsScheme(srv.URL), nil)
	require.NoError(t, err)
	client := NewClient(conn)

	const n = 20
	done := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		go func() {
			client.Close(websocket.CloseNormalClosure, nil)
			done <- struct{}{}
		}()
	}
	for i := 0; i < n; i++ {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Close blocked: concurrent/repeated Close is not safe")
		}
	}
}

// TestClient_MessageCounts verifies the client tracks data messages sent to and
// received from the peer (and does not count ping/pong).
func TestClient_MessageCounts(t *testing.T) {
	const sendN = 3 // peer -> client (counted as received)
	const writeN = 5 // client -> peer (counted as sent)

	// The upstream sends sendN messages to the client, then drains whatever the
	// client writes back so the write pump can flush.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for i := 0; i < sendN; i++ {
			if err := conn.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
				return
			}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.DefaultDialer.Dial(wsScheme(srv.URL), nil)
	require.NoError(t, err)
	client := NewClient(conn)
	t.Cleanup(func() { client.destroy(nil) })

	// Drain everything the peer sent so readPump advances its counter.
	for i := 0; i < sendN; i++ {
		<-client.Read()
	}
	for i := 0; i < writeN; i++ {
		client.Write([]byte("world"))
	}

	assert.Eventually(t, func() bool {
		return client.MessagesReceived() == sendN && client.MessagesSent() == writeN
	}, 2*time.Second, 10*time.Millisecond,
		"received=%d sent=%d", client.MessagesReceived(), client.MessagesSent())
}

// TestTrackPending: only requests with an id are tracked. A request without an
// id is a JSON-RPC notification that gets no response, so tracking pending[""]
// would only create a stale entry that misattributes a later id:null response.
func TestTrackPending(t *testing.T) {
	pending := map[string]string{}

	trackPending(pending, rpc.NewRequest("1", "eth_call", nil))
	trackPending(pending, rpc.NewRequest("", "eth_subscribe", nil))

	assert.Equal(t, "eth_call", pending["1"])
	_, ok := pending[""]
	assert.False(t, ok, "a request with no id must not be tracked")
}

// TestIncomingWebsocketHandler_BTCMethodFilter: the Bitcoin method allowlist is
// enforced on WebSocket too, not just HTTP. A disallowed method is rejected by
// the proxy (the upstream mock would answer -32601), a batch containing one is
// rejected in full, and allowed methods still reach the provider.
func TestIncomingWebsocketHandler_BTCMethodFilter(t *testing.T) {
	p := wsProvider(t, "p", map[string]any{"getblockcount": 100, "getbalance": 1}, http.StatusSwitchingProtocols)
	ep := &core.Endpoint{Name: "btc", ChainID: "mainnet", Kind: core.KindBTC, Providers: []*core.Provider{p}}
	p.Endpoint = ep
	p.MarkHealthy(0)

	c, _ := dial(t, proxyURL(t, ep))

	sendRPC(t, c, "1", "getbalance")
	res := readRPC(t, c)
	assert.Equal(t, "1", res.GetID())
	code, err := res.GetError()
	assert.Equal(t, rpc.CodeResourceUnavailable, code)
	assert.ErrorContains(t, err, "method not allowed: getbalance")

	batch := `[{"jsonrpc":"2.0","id":"2","method":"getblockcount","params":[]},` +
		`{"jsonrpc":"2.0","id":"3","method":"getbalance","params":[]}]`
	require.NoError(t, c.WriteMessage(websocket.TextMessage, []byte(batch)))
	for i := 0; i < 2; i++ {
		res := readRPC(t, c)
		code, _ := res.GetError()
		assert.Equal(t, rpc.CodeResourceUnavailable, code, "id %s: the whole batch is rejected", res.GetID())
	}

	sendRPC(t, c, "4", "getblockcount")
	res = readRPC(t, c)
	assert.Equal(t, "4", res.GetID())
	assert.False(t, res.IsError(), "allowed method must reach the provider")
}

// TestIncomingWebsocketHandler_AllowedMethods: the endpoint's allowed_methods
// are enforced on WebSocket too, for subscriptions as well.
func TestIncomingWebsocketHandler_AllowedMethods(t *testing.T) {
	p := wsProvider(t, "p", map[string]any{"eth_call": "0x1", "eth_subscribe": "0x2", "txpool_content": "0x3"}, http.StatusSwitchingProtocols)
	ep := &core.Endpoint{Name: "eth", ChainID: "1", Kind: core.KindEth, Providers: []*core.Provider{p}, AllowedMethods: []string{"eth_call"}}
	p.Endpoint = ep
	p.MarkHealthy(0)

	c, _ := dial(t, proxyURL(t, ep))

	for _, method := range []string{"txpool_content", "eth_subscribe"} {
		sendRPC(t, c, method, method)
		code, err := readRPC(t, c).GetError()
		assert.Equal(t, rpc.CodeResourceUnavailable, code)
		assert.ErrorContains(t, err, "method not allowed: "+method)
	}

	sendRPC(t, c, "1", "eth_call")
	res := readRPC(t, c)
	assert.Equal(t, "1", res.GetID())
	assert.False(t, res.IsError(), "allowed method must reach the provider")
}

// TestIncomingWebsocketHandler_NullBatchEntry: a batch with a null in it is a
// bad request like any other: it's dropped, and the connection stays usable.
func TestIncomingWebsocketHandler_NullBatchEntry(t *testing.T) {
	ep := wsEndpoint(t, wsProvider(t, "p", healthyWSMethods(), http.StatusSwitchingProtocols))

	c, _ := dial(t, proxyURL(t, ep))
	require.NoError(t, c.WriteMessage(websocket.TextMessage, []byte(`[null]`)))

	sendRPC(t, c, "1", "eth_blockNumber")
	assert.Equal(t, "0x10", resultString(t, readRPC(t, c)))
}

// TestIncomingWebsocketHandler_BatchTooLarge: a batch over the limit is a bad
// request like any other, and none of it reaches the provider.
func TestIncomingWebsocketHandler_BatchTooLarge(t *testing.T) {
	ep := wsEndpoint(t, wsProvider(t, "p", healthyWSMethods(), http.StatusSwitchingProtocols))

	c, _ := dial(t, proxyURL(t, ep))
	entry := `{"jsonrpc":"2.0","id":"batch","method":"eth_blockNumber"}`
	batch := "[" + strings.Repeat(entry+",", rpc.MaxBatchSize) + entry + "]"
	require.NoError(t, c.WriteMessage(websocket.TextMessage, []byte(batch)))

	sendRPC(t, c, "1", "eth_blockNumber")
	res := readRPC(t, c)
	assert.Equal(t, "1", res.GetID(), "the first answer is to the next request")
	assert.Equal(t, "0x10", resultString(t, res))
}

// talkativeProvider is a WebSocket upstream that sends msg as soon as it's
// connected to, without being asked anything.
func talkativeProvider(t *testing.T, msg string) *core.Provider {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(msg))
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(srv.Close)
	return &core.Provider{Name: "talkative", Ws: wsScheme(srv.URL)}
}

// TestIncomingWebsocketHandler_ProviderSpeaksFirst: what a provider sends
// before the client is connected waits until it is.
func TestIncomingWebsocketHandler_ProviderSpeaksFirst(t *testing.T) {
	t.Run("bad data", func(t *testing.T) {
		ep := wsEndpoint(t, talkativeProvider(t, "not json"))

		// No client yet: nothing may act on it.
		proxy, cancel := newTestProxy(ep)
		defer cancel(nil)
		require.NoError(t, proxy.DialProvider(ep, ep.Providers[0]))
		time.Sleep(50 * time.Millisecond)
		proxy.ProviderConn.Close(websocket.CloseGoingAway, nil)

		c, _ := dial(t, proxyURL(t, ep))
		_, err := readUntilClose(c)
		var netErr interface{ Timeout() bool }
		require.Error(t, err)
		assert.False(t, errors.As(err, &netErr) && netErr.Timeout(), "the connection should be closed, got: %v", err)
	})

	t.Run("notification", func(t *testing.T) {
		ep := wsEndpoint(t, talkativeProvider(t, `{"jsonrpc":"2.0","method":"hello","params":[1]}`))
		c, _ := dial(t, proxyURL(t, ep))
		_, msg, err := c.ReadMessage()
		require.NoError(t, err)
		assert.JSONEq(t, `{"jsonrpc":"2.0","method":"hello","params":[1]}`, string(msg))
	})
}

// TestCloseOnPanic: a panic in a pump closes that connection, both ways, and
// goes no further.
func TestCloseOnPanic(t *testing.T) {
	ep := wsEndpoint(t, wsProvider(t, "p", healthyWSMethods(), http.StatusSwitchingProtocols))
	proxy, cancel := newTestProxy(ep)
	defer cancel(nil)
	require.NoError(t, proxy.DialProvider(ep, ep.Providers[0]))

	client, _ := dial(t, ep.Providers[0].Ws)
	proxy.ClientConn = NewClient(client)

	assert.NotPanics(t, func() {
		defer proxy.closeOnPanic()
		panic("boom")
	})
	for _, ctx := range []context.Context{proxy.ctx, proxy.ClientConn.ctx, proxy.ProviderConn.ctx} {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("not closed")
		}
	}
}
