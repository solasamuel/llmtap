package anthropic

import "testing"

// AC3.7.1: a response with no usage has unknown token counts.
func TestMissingUsageIsUnknown(t *testing.T) {
	const msg = `"type":"message","role":"assistant","content":[{"type":"text","text":"Hi"}],"stop_reason":"end_turn"`
	_, u, err := Adapter{}.ParseResponse([]byte(`{` + msg + `}`))
	if err != nil || !u.Unknown {
		t.Errorf("no usage: %+v, %v; want unknown", u, err)
	}
	_, u, err = Adapter{}.ParseResponse([]byte(`{` + msg + `,"usage":{"input_tokens":0,"output_tokens":0}}`))
	if err != nil || u.Unknown {
		t.Errorf("zero usage: %+v, %v; want known zeros", u, err)
	}
}
