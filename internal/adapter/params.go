package adapter

import (
	"encoding/json"
	"fmt"

	"github.com/solasamuel/llmtap/internal/jsonx"
)

// MergeParams applies a parameter override to the top level of a request:
// each key replaces the captured value whole, and a nil value removes it.
func MergeParams(top map[string]json.RawMessage, params map[string]any) error {
	for name, v := range params {
		if v == nil {
			delete(top, name)
			continue
		}
		raw, err := jsonx.Marshal(v)
		if err != nil {
			return fmt.Errorf("parameter %q: %w", name, err)
		}
		top[name] = raw
	}
	return nil
}
