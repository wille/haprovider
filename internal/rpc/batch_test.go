package rpc

import (
	"encoding/json"
	"errors"
	"strings"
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

// batchOf returns a batch of n copies of entry.
func batchOf(n int, entry string) []byte {
	return []byte("[" + strings.Repeat(entry+",", n-1) + entry + "]")
}

// Only the entries of the batch itself count towards MaxBatchSize, not what's
// inside them.
func TestBatchTooLarge(t *testing.T) {
	entries := map[string]string{
		"empty":             `{}`,
		"request":           `{"jsonrpc":"2.0","id":1,"method":"m","params":["0x1","latest"]}`,
		"response":          `{"jsonrpc":"2.0","id":1,"result":{"a":[1,2,[3,4]],"b":{}}}`,
		"commas in string":  `{"jsonrpc":"2.0","id":1,"method":"a,b,c","result":",,,"}`,
		"braces in string":  `{"jsonrpc":"2.0","id":1,"method":"]}[{","result":"}]"}`,
		"quotes in string":  `{"jsonrpc":"2.0","id":1,"method":"\",]}","result":"\\\","}`,
		"backslash at end":  `{"jsonrpc":"2.0","id":1,"method":"\\","result":"\\"}`,
		"spaces and breaks": " {\n\"id\" : 1 ,\t\"method\":\"m\" } ",
	}
	for name, entry := range entries {
		t.Run(name, func(t *testing.T) {
			req, err := DecodeBatchRequest(batchOf(MaxBatchSize, entry))
			if err != nil || len(req.Requests) != MaxBatchSize {
				t.Errorf("request at the limit: err = %v", err)
			}
			if _, err := DecodeBatchRequest(batchOf(MaxBatchSize+1, entry)); !errors.Is(err, ErrTooManyEntries) {
				t.Errorf("request over the limit: err = %v", err)
			}

			res, err := DecodeBatchResponse(batchOf(MaxBatchSize, entry))
			if err != nil || len(res.Responses) != MaxBatchSize {
				t.Errorf("response at the limit: err = %v", err)
			}
			if _, err := DecodeBatchResponse(batchOf(MaxBatchSize+1, entry)); !errors.Is(err, ErrTooManyEntries) {
				t.Errorf("response over the limit: err = %v", err)
			}
		})
	}
}
