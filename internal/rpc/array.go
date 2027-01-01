package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrTooManyEntries is returned when decoding an array, such as a batch, with
// more entries than allowed.
var ErrTooManyEntries = errors.New("too many entries")

// maxParams is the most params DecodeParams accepts, well over what any method
// it's used for takes.
const maxParams = 16

// DecodeParams decodes the params array of a call.
func DecodeParams[T any](params json.RawMessage) ([]T, error) {
	return decodeArray[T](params, maxParams)
}

// decodeArray decodes the JSON array b. It gives up as soon as there are more
// than limit entries, as a decoded entry can take many times the memory its JSON
// does.
func decodeArray[T any](b []byte, limit int) ([]T, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	start, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if start != json.Delim('[') {
		return nil, fmt.Errorf("not an array: %s", FormatRawBody(string(b)))
	}

	var entries []T
	for dec.More() {
		if len(entries) == limit {
			return nil, ErrTooManyEntries
		}
		var entry T
		if err := dec.Decode(&entry); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}

	// The closing bracket.
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return entries, nil
}
