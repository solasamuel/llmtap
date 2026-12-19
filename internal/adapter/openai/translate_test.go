package openai

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
)

func TestPortable(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	p, rest := Adapter{}.Portable(map[string]json.RawMessage{
		"max_tokens": raw(`10`), "max_completion_tokens": raw(`20`), "temperature": raw(`0.50`), "top_p": raw(`1`),
		"stop": raw(`"END"`), "seed": raw(`1`), "logprobs": raw(`null`), "response_format": raw(`{}`),
	})
	sort.Strings(rest)
	if string(p.MaxTokens) != "20" || string(p.Temperature) != "0.50" || string(p.TopP) != "1" || !reflect.DeepEqual(p.Stop, []string{"END"}) {
		t.Errorf("portable = %+v", p)
	}
	if !reflect.DeepEqual(rest, []string{"response_format", "seed"}) {
		t.Errorf("not portable = %v; a null parameter is not set and must not be listed", rest)
	}

	p, rest = Adapter{}.Portable(map[string]json.RawMessage{"max_tokens": raw(`10`), "max_completion_tokens": raw(`null`), "stop": raw(`["a","b"]`)})
	if string(p.MaxTokens) != "10" || !reflect.DeepEqual(p.Stop, []string{"a", "b"}) || rest != nil {
		t.Errorf("portable = %+v, rest %v", p, rest)
	}
	if _, rest = (Adapter{}).Portable(map[string]json.RawMessage{"stop": raw(`{"odd":1}`)}); !reflect.DeepEqual(rest, []string{"stop"}) {
		t.Errorf("a stop value of an unknown shape was accepted: rest = %v", rest)
	}
}
