package rpc

import (
	"encoding/json"
	"errors"
	"testing"
)

// An array over the limit is refused without decoding all of it.
func TestTooManyEntries_StopsEarly(t *testing.T) {
	batch := batchOf(100_000, `{}`)
	params := batchOf(100_000, `1`)

	for name, decode := range map[string]func() error{
		"requests":  func() error { return new(BatchRequest).UnmarshalJSON(batch) },
		"responses": func() error { return new(BatchResponse).UnmarshalJSON(batch) },
		"params":    func() error { _, err := DecodeParams[json.RawMessage](params); return err },
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			allocs := testing.AllocsPerRun(5, func() { err = decode() })
			if !errors.Is(err, ErrTooManyEntries) {
				t.Errorf("err = %v", err)
			}
			if allocs > 2000 {
				t.Errorf("%.0f allocations to refuse 100,000 entries", allocs)
			}
		})
	}
}

func TestDecodeParams(t *testing.T) {
	got, err := DecodeParams[string](json.RawMessage(` [ "0x1" , "latest" ] `))
	if err != nil || len(got) != 2 || got[0] != "0x1" || got[1] != "latest" {
		t.Errorf("got %q, err = %v", got, err)
	}

	got, err = DecodeParams[string](json.RawMessage(`[]`))
	if err != nil || len(got) != 0 {
		t.Errorf("no params: got %q, err = %v", got, err)
	}

	if _, err := DecodeParams[json.RawMessage](batchOf(maxParams, `1`)); err != nil {
		t.Errorf("at the limit: err = %v", err)
	}

	for _, params := range []string{``, `null`, `{"a":1}`, `"0x1"`, `["0x1"`, `["0x1",]`, `["0x1" "0x2"]`, `[1]`} {
		if got, err := DecodeParams[string](json.RawMessage(params)); err == nil {
			t.Errorf("params %s: got %q, want an error", params, got)
		}
	}
}
