package openai

import "testing"

// AC3.7.1: a response with no usage has unknown token counts.
func TestMissingUsageIsUnknown(t *testing.T) {
	const msg = `"choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}]`
	_, u, err := Adapter{}.ParseResponse([]byte(`{"id":"c","object":"chat.completion","model":"m",` + msg + `}`))
	if err != nil || !u.Unknown {
		t.Errorf("no usage: %+v, %v; want unknown", u, err)
	}
	_, u, err = Adapter{}.ParseResponse([]byte(`{"id":"c","object":"chat.completion","model":"m",` + msg + `,"usage":null}`))
	if err != nil || !u.Unknown {
		t.Errorf("null usage: %+v, %v; want unknown", u, err)
	}
	_, u, err = Adapter{}.ParseResponse([]byte(`{"id":"c","object":"chat.completion","model":"m",` + msg + `,"usage":{"prompt_tokens":0,"completion_tokens":0}}`))
	if err != nil || u.Unknown {
		t.Errorf("zero usage: %+v, %v; want known zeros", u, err)
	}
}
