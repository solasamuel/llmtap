package model

import (
	"encoding/json"
	"testing"
)

// AC3.7.1: token counts a response did not carry are null in JSON, not
// zero, and what was written before this existed reads and writes as it did.
func TestUnknownUsageIsNullInJSON(t *testing.T) {
	known := Usage{InputTokens: 12, OutputTokens: 6, CacheReadTokens: 3}
	b, err := json.Marshal(known)
	if want := `{"input_tokens":12,"output_tokens":6,"cache_read_tokens":3,"cache_write_tokens":0}`; err != nil || string(b) != want {
		t.Fatalf("known usage = %s, %v; want %s", b, err, want)
	}
	b, err = json.Marshal(Usage{Unknown: true})
	if want := `{"input_tokens":null,"output_tokens":null,"cache_read_tokens":null,"cache_write_tokens":null}`; err != nil || string(b) != want {
		t.Fatalf("unknown usage = %s, %v; want %s", b, err, want)
	}
	var u Usage
	if err := json.Unmarshal(b, &u); err != nil || !u.Unknown {
		t.Errorf("nulls read back as %+v, %v; want unknown", u, err)
	}
	u = Usage{}
	if err := json.Unmarshal([]byte(`{"input_tokens":0,"output_tokens":0,"cache_read_tokens":0,"cache_write_tokens":0}`), &u); err != nil || u.Unknown {
		t.Errorf("zeros read back as %+v, %v; want known zeros", u, err)
	}
	u = Usage{}
	if err := json.Unmarshal([]byte(`{"input_tokens":7,"output_tokens":2,"cache_read_tokens":0,"cache_write_tokens":1,"cache_write_1h_tokens":1,"fast":true}`), &u); err != nil ||
		u != (Usage{InputTokens: 7, OutputTokens: 2, CacheWriteTokens: 1, CacheWrite1hTokens: 1, Fast: true}) {
		t.Errorf("read back %+v, %v", u, err)
	}
	// A struct that holds a Usage by value marshals it the same way.
	b, _ = json.Marshal(struct {
		Usage Usage `json:"usage"`
	}{Usage{Unknown: true}})
	if string(b) != `{"usage":{"input_tokens":null,"output_tokens":null,"cache_read_tokens":null,"cache_write_tokens":null}}` {
		t.Errorf("embedded: %s", b)
	}
}
