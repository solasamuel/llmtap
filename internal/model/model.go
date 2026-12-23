// Package model holds llmtap's provider-neutral types. It depends on
// nothing else in llmtap; adapters translate wire formats into these types
// and everything downstream of an adapter works on them alone.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Case is one golden request/response pair.
//
// It keeps the provider's request twice. Request is the raw body, used for
// replay against the same provider so that fields llmtap does not model
// survive. Canonical is the provider-neutral view, used by the judge, the
// report, filters and cross-provider replay.
type Case struct {
	ID         int64     `json:"id,omitempty"`
	CapturedAt time.Time `json:"captured_at,omitzero"`
	Provider   string    `json:"provider"`           // adapter name, e.g. "anthropic"
	Endpoint   string    `json:"endpoint,omitempty"` // request path, e.g. "/v1/messages"
	// Headers are the request headers kept with the case: the ones a replay
	// sends again, such as the API version. Never a credential.
	Headers map[string][]string `json:"headers,omitempty"`
	Model   string              `json:"model"`
	// Params holds the request's generation parameters by their provider
	// name. Values stay as raw JSON so numbers keep their exact text.
	Params    map[string]json.RawMessage `json:"params,omitempty"`
	Request   json.RawMessage            `json:"request"`
	Canonical Conversation               `json:"canonical"`
	// Response is the provider response in non-streaming shape, whether or
	// not it was captured as a stream.
	Response    json.RawMessage `json:"response"`
	Output      Output          `json:"output"`
	Stream      bool            `json:"stream"` // captured as a server-sent event stream
	PromptFP    string          `json:"prompt_fp,omitempty"`
	RequestHash string          `json:"request_hash,omitempty"`
	LatencyMs   int64           `json:"latency_ms,omitempty"`
	TTFBMs      int64           `json:"ttfb_ms,omitempty"`
	Usage       Usage           `json:"usage"`
	CostUSD     *float64        `json:"cost_usd,omitempty"` // nil: the model's price is unknown
	HitCount    int             `json:"hit_count,omitempty"`
	// Copy tells apart cases with the same request that were stored with
	// deduplication off: 0 for the first, 1 for the next, and so on.
	Copy int      `json:"copy,omitempty"`
	Tags []string `json:"tags,omitempty"`
	// Route names the route the request came through. Empty means the
	// default route, which is what a configuration without a route table
	// has, so cases from before routes existed read and export as they
	// always did; RouteName gives the name either way. It comes from the
	// configuration, never from the request.
	Route string `json:"route,omitempty"`
	// Timings are the prefill and decode figures the server reported for
	// this response, or nil when it reported none.
	Timings *Timings `json:"timings,omitempty"`
	// ServedModel is what the server was serving when the case was
	// captured, for a route that can say; nil when unknown.
	ServedModel *ServedModel `json:"served_model,omitempty"`
	// Egress says where the case may be sent: EgressLocal for a case
	// captured through a private route, which is never replayed against
	// or judged by a host that is not local; empty for any other case.
	// It comes from the configuration, never from the request.
	Egress string `json:"egress,omitempty"`
	// Agent labels which agent sent the request, when the request or its
	// route said: see ValidAgent. It is a convenience for finding cases,
	// not an identity: any client can send any label.
	Agent string `json:"agent,omitempty"`
}

// EgressLocal marks a case that must stay on local hosts.
const EgressLocal = "local"

// Private reports whether the case must stay on local hosts.
func (c Case) Private() bool { return c.Egress == EgressLocal }

// Timings is what a server says about how long a response took to
// produce: tokens read from the prompt and tokens generated, with the
// time each took. llama-server reports them; hosted APIs do not.
type Timings struct {
	PromptN     int     `json:"prompt_n"`     // prompt tokens processed
	PredictedN  int     `json:"predicted_n"`  // tokens generated
	CacheN      int     `json:"cache_n"`      // prompt tokens served from the server's cache
	PromptMs    float64 `json:"prompt_ms"`    // time spent on the prompt
	PredictedMs float64 `json:"predicted_ms"` // time spent generating
}

// RouteName is the name of the route the case came through.
func (c Case) RouteName() string {
	if c.Route == "" {
		return DefaultRoute
	}
	return c.Route
}

// DefaultRoute is the route of a case captured without a route table.
const DefaultRoute = "default"

// ValidRouteName reports whether s can name a route: 1 to 64 characters
// of a-z, 0-9 and -.
func ValidRouteName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// ValidAgent reports whether s can be an agent label: 1 to 64 bytes of
// letters, digits, ".", "_" and "-".
func ValidAgent(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// NoPrompt is the prompt fingerprint of a request with no system prompt.
const NoPrompt = "none"

// PromptFingerprint names a system prompt: the first 12 hex characters of
// the SHA-256 of its text with every run of whitespace collapsed to one
// space, so reflowing a prompt does not change its name. Stores hold these
// values, so the algorithm must not change.
func PromptFingerprint(system string) string {
	words := strings.Fields(system)
	if len(words) == 0 {
		return NoPrompt
	}
	sum := sha256.Sum256([]byte(strings.Join(words, " ")))
	return hex.EncodeToString(sum[:])[:12]
}

// Conversation is the provider-neutral view of a request.
type Conversation struct {
	System   []Block   `json:"system,omitempty"`
	Messages []Message `json:"messages"`
	Tools    []Tool    `json:"tools,omitempty"`
	// ToolChoice is the provider's tool_choice value, untranslated.
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
	// ProviderFeatures names request features that the canonical view does
	// not carry and that have no equivalent on another provider, such as
	// "cache_control". Cross-provider replay refuses a case that has any.
	ProviderFeatures []string `json:"provider_features,omitempty"`
	// Platform is the cloud platform the request was sent through
	// ("bedrock", "vertex", "foundry", "aws"), or "" for the provider's
	// own API. The case is stored in the provider's own form either way.
	Platform string `json:"platform,omitempty"`
}

// Provider features llmtap names. A case with any of them cannot be
// replayed against another provider.
const (
	// FeatureCacheControl: the request marks content for the prompt cache.
	FeatureCacheControl = "cache_control"
	// FeatureSystemInConversation: a system message sits among the turns.
	// It is part of the conversation, not of the system prompt, and a
	// prompt override does not reach it.
	FeatureSystemInConversation = "system_in_conversation"
	// FeatureExternalReference: the request points at a file or a
	// container the provider holds. The case replays only while that
	// still exists, and only for the account that owns it.
	FeatureExternalReference = "external_reference"
)

// Roles of a Message. A provider role with no canonical equivalent is kept
// as the provider spelled it.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleSystem    = "system" // a system message that is not at the start of the conversation
)

// Message is one turn. Tool results are blocks in a user turn, whichever
// way the provider sent them.
type Message struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

// Block types the canonical model gives a shape to. A provider block of
// any other type keeps the provider's type name and its JSON in Raw.
const (
	BlockText       = "text"
	BlockImage      = "image"    // content is in the raw request only
	BlockDocument   = "document" // content is in the raw request only
	BlockToolUse    = "tool_use"
	BlockToolResult = "tool_result"
	BlockThinking   = "thinking"
	BlockRefusal    = "refusal" // the model declined; Text holds what it said
)

// Block is one piece of content in a message or an output.
type Block struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"` // text, thinking, refusal

	// Tool call.
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// Tool result.
	ToolUseID string  `json:"tool_use_id,omitempty"`
	Content   []Block `json:"content,omitempty"`
	IsError   bool    `json:"is_error,omitempty"`

	// Raw is the provider's block, for types the model gives no shape to.
	Raw json.RawMessage `json:"raw,omitempty"`
}

// Tool is a tool the request offered to the model.
type Tool struct {
	// Type is empty for a tool the caller defined with a schema, and the
	// provider's type name for a provider-run tool such as web search.
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Raw         json.RawMessage `json:"raw,omitempty"` // provider-run tools only
}

// Canonical stop reasons. Anything else is reported as StopOther, with the
// provider's own value in Output.ProviderStopReason.
const (
	StopEndTurn       = "end_turn"
	StopMaxTokens     = "max_tokens"
	StopSequence      = "stop_sequence"
	StopToolUse       = "tool_use"
	StopRefusal       = "refusal"
	StopContentFilter = "content_filter"
	StopPauseTurn     = "pause_turn"
	StopOther         = "other"
)

// Output is the provider-neutral view of a response.
type Output struct {
	Blocks             []Block `json:"blocks"`
	StopReason         string  `json:"stop_reason,omitempty"`
	ProviderStopReason string  `json:"provider_stop_reason,omitempty"`
	// StopCategory is why the provider's safeguards declined, when the
	// stop reason is a refusal and the provider says: "cyber", for one.
	StopCategory string `json:"stop_category,omitempty"`
	// Timings are the server's own figures for this response, when it
	// sends any. ParseResponse sets them; they are stored with the case
	// or the result, not as part of the output.
	Timings *Timings `json:"-"`
}

// Usage counts tokens. InputTokens excludes cached tokens on every
// provider: tokens read from a cache are in CacheReadTokens and tokens
// written to one in CacheWriteTokens, so the four never overlap.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	// CacheWrite1hTokens are the cache writes, among CacheWriteTokens,
	// that are kept for an hour. They cost more than the 5-minute ones.
	CacheWrite1hTokens int64 `json:"cache_write_1h_tokens,omitempty"`
	// Fast: the provider ran the request in its fast mode, at that
	// mode's price.
	Fast bool `json:"fast,omitempty"`
	// Unknown: the response carried no usage, so the counts above are not
	// known. They are zero in memory and must not be read as zero tokens:
	// such a call has no cost, and JSON writes its counts as null.
	Unknown bool `json:"-"`
}

// SystemText is the text of the system prompt, one line per text block.
func (c Conversation) SystemText() string { return joinText(c.System) }

// Text is the visible text of the output. Thinking is never included.
func (o Output) Text() string { return joinText(o.Blocks) }

func joinText(blocks []Block) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == BlockText {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Override is the change under test: what a replay alters in a captured
// request. Everything it does not name is replayed as captured.
type Override struct {
	Prompt      *string        `json:"prompt,omitempty"`       // replaces the system prompt
	PromptPatch []Patch        `json:"prompt_patch,omitempty"` // find and replace inside the system prompt
	Model       *string        `json:"model,omitempty"`        // replaces the model
	Params      map[string]any `json:"params,omitempty"`       // merged per key; a nil value deletes the key
	// ExpectServed names the model a local server must be serving: its
	// served name, its file name or the SHA-256 of its file. The change
	// under test is then the model behind the server, and the requests
	// are sent as captured.
	ExpectServed string `json:"expect_served,omitempty"`
}

// Patch replaces every occurrence of Find in the system prompt.
type Patch struct {
	Find    string `json:"find"`
	Replace string `json:"replace"`
}

// IsZero reports whether the override changes nothing.
func (o Override) IsZero() bool {
	return o.Prompt == nil && len(o.PromptPatch) == 0 && o.Model == nil && len(o.Params) == 0 && o.ExpectServed == ""
}

// reservedParams are request fields that a parameter override must not
// reach: each has its own override, or is never changed by a replay.
var reservedParams = map[string]string{
	"model":    "use the model override",
	"system":   "use the prompt override",
	"messages": "a replay never changes the conversation",
	"tools":    "a replay never changes the tools",
	"stream":   "a replay is never streamed",
}

// Validate reports an override that cannot be applied to any case.
func (o Override) Validate() error {
	if o.Prompt != nil && len(o.PromptPatch) > 0 {
		return errors.New("a prompt and a prompt patch cannot be combined: the patch would have nothing of the original to edit")
	}
	if o.Model != nil && strings.TrimSpace(*o.Model) == "" {
		return errors.New("model override is empty")
	}
	for i, p := range o.PromptPatch {
		if p.Find == "" {
			return fmt.Errorf("prompt patch %d has nothing to find", i+1)
		}
	}
	for name, v := range o.Params {
		if name == "" {
			return errors.New("parameter override with an empty name")
		}
		if why, reserved := reservedParams[name]; reserved {
			return fmt.Errorf("%q cannot be set as a parameter: %s", name, why)
		}
		if _, err := json.Marshal(v); err != nil {
			return fmt.Errorf("parameter %q cannot be encoded as JSON: %w", name, err)
		}
	}
	return nil
}

// ErrPatchNoMatch reports a prompt patch that found nothing to replace in
// a case's system prompt.
var ErrPatchNoMatch = errors.New("prompt patch matched nothing")

// PatchNoMatch is ErrPatchNoMatch for one patch.
func PatchNoMatch(find string) error {
	return fmt.Errorf("%w: %q does not occur in the system prompt", ErrPatchNoMatch, find)
}

// ApplyPatches applies each patch in turn to every text of a system
// prompt, each patch working on the result of the one before. It returns
// new texts and leaves the input alone. A patch that occurs in none of the
// texts is an ErrPatchNoMatch.
func ApplyPatches(texts []string, patches []Patch) ([]string, error) {
	out := append([]string(nil), texts...)
	for _, p := range patches {
		found := false
		for i, s := range out {
			if strings.Contains(s, p.Find) {
				found = true
				out[i] = strings.ReplaceAll(s, p.Find, p.Replace)
			}
		}
		if !found {
			return nil, PatchNoMatch(p.Find)
		}
	}
	return out, nil
}
