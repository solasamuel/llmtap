package model

import "encoding/json"

// usageJSON is Usage as it is written when the counts are known.
type usageJSON struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	CacheReadTokens    int64 `json:"cache_read_tokens"`
	CacheWriteTokens   int64 `json:"cache_write_tokens"`
	CacheWrite1hTokens int64 `json:"cache_write_1h_tokens,omitempty"`
	Fast               bool  `json:"fast,omitempty"`
}

const unknownUsageJSON = `{"input_tokens":null,"output_tokens":null,"cache_read_tokens":null,"cache_write_tokens":null}`

// MarshalJSON writes unknown counts as nulls, so that nothing reading the
// JSON takes them for zero. Known counts are written as they always were.
func (u Usage) MarshalJSON() ([]byte, error) {
	if u.Unknown {
		return []byte(unknownUsageJSON), nil
	}
	return json.Marshal(usageJSON{u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.CacheWrite1hTokens, u.Fast})
}

// UnmarshalJSON reads what MarshalJSON writes: a null input count means
// the counts are unknown.
func (u *Usage) UnmarshalJSON(b []byte) error {
	var probe struct {
		InputTokens *int64 `json:"input_tokens"`
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return err
	}
	if _, present := raw["input_tokens"]; present && probe.InputTokens == nil {
		*u = Usage{Unknown: true}
		return nil
	}
	var known usageJSON
	if err := json.Unmarshal(b, &known); err != nil {
		return err
	}
	*u = Usage{InputTokens: known.InputTokens, OutputTokens: known.OutputTokens, CacheReadTokens: known.CacheReadTokens,
		CacheWriteTokens: known.CacheWriteTokens, CacheWrite1hTokens: known.CacheWrite1hTokens, Fast: known.Fast}
	return nil
}
