package rpc

import (
	"encoding/json"
	"errors"
	"testing"
)

// Incoming single request should be serialized as a single object
func TestNoBatchRequest(t *testing.T) {
	req := BatchRequest{}
	err := json.Unmarshal([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x1", false]}`), &req)
	if err != nil {
		t.Fatalf("error unmarshalling batch request: %v", err)
	}

	if req.IsBatch {
		t.Fatalf("single request IsBatch=true")
	}

	b, err := SerializeBatchRequest(&req)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if b[0] != '{' {
		t.Fatalf("expected single request to be serialized as a single object")
	}
}

func TestBatchRequest(t *testing.T) {
	req := BatchRequest{}
	err := json.Unmarshal([]byte(`[{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x1", false]},{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x1", false]}]`), &req)
	if err != nil {
		t.Fatalf("error unmarshalling batch request: %v", err)
	}

	if !req.IsBatch {
		t.Fatalf("batch request IsBatch=false")
	}

	if len(req.Requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(req.Requests))
	}

	b, err := SerializeBatchRequest(&req)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if b[0] != '[' {
		t.Fatalf("expected batch request to be serialized as an array")
	}
}

func TestNoBatchResponse(t *testing.T) {
	res := BatchResponse{}
	err := json.Unmarshal([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`), &res)
	if err != nil {
		t.Fatalf("error unmarshalling batch response: %v", err)
	}

	if res.IsBatch {
		t.Fatalf("single response IsBatch=true")
	}

	b, err := SerializeBatchResponse(&res)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if b[0] != '{' {
		t.Fatalf("expected single response to be serialized as a single object")
	}
}

func TestBatchResponse(t *testing.T) {
	res := BatchResponse{}
	err := json.Unmarshal([]byte(`[{"jsonrpc":"2.0","id":1,"result":"0x1"}]`), &res)
	if err != nil {
		t.Fatalf("error unmarshalling batch response: %v", err)
	}

	if !res.IsBatch {
		t.Fatalf("batch response IsBatch=false")
	}

	b, err := SerializeBatchResponse(&res)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if b[0] != '[' {
		t.Fatalf("expected batch response to be serialized as an array")
	}
}

// TestEmptyBatchRequest: "[]" is an Invalid Request per JSON-RPC 2.0 and is
// rejected at decode time, so it can never reach a provider.
func TestEmptyBatchRequest(t *testing.T) {
	for _, body := range []string{`[]`, ` [ ] `} {
		if _, err := DecodeBatchRequest([]byte(body)); !errors.Is(err, ErrEmptyBatch) {
			t.Errorf("body %q: got error %v, want ErrEmptyBatch", body, err)
		}
	}
}

// A null in a batch decodes to a nil pointer: it's refused rather than left for
// whoever handles the batch to dereference.
func TestBatchNullEntry(t *testing.T) {
	for _, body := range []string{`[null]`, `[{"jsonrpc":"2.0","id":1,"method":"eth_chainId"},null]`} {
		if _, err := DecodeBatchRequest([]byte(body)); !errors.Is(err, errNullEntry) {
			t.Errorf("request %s: err = %v", body, err)
		}
	}
	for _, body := range []string{`[null]`, `[{"jsonrpc":"2.0","id":1,"result":"0x1"},null]`} {
		if _, err := DecodeBatchResponse([]byte(body)); !errors.Is(err, errNullEntry) {
			t.Errorf("response %s: err = %v", body, err)
		}
	}
}
