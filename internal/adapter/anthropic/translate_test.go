package anthropic

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
)

func TestPortable(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	p, rest := Adapter{}.Portable(map[string]json.RawMessage{
		"max_tokens": raw(`10`), "temperature": raw(`0.50`), "top_p": raw(`1`), "stop_sequences": raw(`["END"]`),
		"top_k": raw(`5`), "thinking": raw(`{"type":"adaptive"}`), "service_tier": raw(`null`),
	})
	sort.Strings(rest)
	if string(p.MaxTokens) != "10" || string(p.Temperature) != "0.50" || string(p.TopP) != "1" || !reflect.DeepEqual(p.Stop, []string{"END"}) {
		t.Errorf("portable = %+v", p)
	}
	if !reflect.DeepEqual(rest, []string{"thinking", "top_k"}) {
		t.Errorf("not portable = %v; a null parameter is not set and must not be listed", rest)
	}
	if _, rest = (Adapter{}).Portable(map[string]json.RawMessage{"stop_sequences": raw(`"END"`)}); !reflect.DeepEqual(rest, []string{"stop_sequences"}) {
		t.Errorf("a stop_sequences value of an unknown shape was accepted: rest = %v", rest)
	}
}
