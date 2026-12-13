// Package openai implements llm.Provider on the OpenAI-compatible
// /v1/chat/completions API with function calling. It works against OpenAI
// itself and against servers that mimic it (vLLM, Ollama, LM Studio,
// OpenRouter). It uses only net/http and encoding/json.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aayushsss1/tidewatch/pkg/llm"
)

// DefaultBaseURL is used when no base URL is given.
const DefaultBaseURL = "https://api.openai.com/v1"

const (
	maxAttempts     = 3 // first try plus two retries on 429/5xx
	maxRetryAfter   = 30 * time.Second
	maxResponseSize = 8 << 20
	maxErrBody      = 512
	httpTimeout     = 5 * time.Minute // backstop; the caller's context is the real budget
)

type provider struct {
	baseURL string
	apiKey  string
	model   string
	client  *http.Client
	backoff time.Duration
	// completionTokens is set once the server has rejected max_tokens in favour of
	// max_completion_tokens (OpenAI's newer models do); later requests use it directly.
	completionTokens atomic.Bool
}

// Option customises New.
type Option func(*provider)

// WithBaseURL sets the API root, for example http://localhost:11434/v1.
// An empty value keeps DefaultBaseURL.
func WithBaseURL(u string) Option {
	return func(p *provider) {
		if u != "" {
			p.baseURL = strings.TrimRight(u, "/")
		}
	}
}

// WithHTTPClient replaces the HTTP client.
func WithHTTPClient(c *http.Client) Option { return func(p *provider) { p.client = c } }

// WithRetryBackoff sets the first retry delay (doubled per retry).
func WithRetryBackoff(d time.Duration) Option { return func(p *provider) { p.backoff = d } }

// New returns a provider for the given model. apiKey may be empty: local
// servers usually need none, and no Authorization header is sent then.
func New(apiKey, model string, opts ...Option) llm.Provider {
	p := &provider{
		baseURL: DefaultBaseURL,
		apiKey:  apiKey,
		model:   model,
		client:  &http.Client{Timeout: httpTimeout},
		backoff: time.Second,
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

func (p *provider) Name() string  { return "openai" }
func (p *provider) Model() string { return p.model }

// Wire types.

type chatRequest struct {
	Model      string        `json:"model"`
	Messages   []chatMessage `json:"messages"`
	Tools      []chatTool    `json:"tools,omitempty"`
	ToolChoice string        `json:"tool_choice,omitempty"`
	MaxTokens  int           `json:"max_tokens,omitempty"`
	// MaxCompletionTokens replaces MaxTokens for servers that reject the latter.
	MaxCompletionTokens int `json:"max_completion_tokens,omitempty"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    *string        `json:"content"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content   *string        `json:"content"`
			ToolCalls []chatToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		// PromptTokensDetails is absent on servers that do not report caching.
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

func (p *provider) Turn(ctx context.Context, req llm.TurnRequest) (llm.TurnResponse, error) {
	cr := chatRequest{Model: p.model, MaxTokens: req.MaxTokens}
	if req.System != "" {
		cr.Messages = append(cr.Messages, chatMessage{Role: "system", Content: new(req.System)})
	}
	for _, m := range req.Messages {
		cm, err := toMessage(m)
		if err != nil {
			return llm.TurnResponse{}, err
		}
		cr.Messages = append(cr.Messages, cm)
	}
	for _, t := range req.Tools {
		params := t.InputSchema
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		cr.Tools = append(cr.Tools, chatTool{Type: "function", Function: chatFunction{
			Name: t.Name, Description: t.Description, Parameters: params,
		}})
	}
	if len(cr.Tools) > 0 {
		// ChoiceFinal is also "auto", as in the anthropic provider: the loop
		// already offers only terminal tools on the final turn, and "required"
		// is not supported by every server.
		cr.ToolChoice = "auto"
	}
	raw, err := p.send(ctx, cr)
	if err != nil {
		return llm.TurnResponse{}, err
	}
	var resp chatResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return llm.TurnResponse{}, fmt.Errorf("openai: decode response: %w", err)
	}
	if len(resp.Choices) == 0 {
		return llm.TurnResponse{}, errors.New("openai: response has no choices")
	}
	ch := resp.Choices[0]
	cached := min(max(resp.Usage.PromptTokensDetails.CachedTokens, 0), resp.Usage.PromptTokens)
	out := llm.TurnResponse{
		Message: llm.Message{Role: llm.RoleAssistant},
		// prompt_tokens includes the cached ones; report them once, as cache reads.
		InputTokens:     max(resp.Usage.PromptTokens-cached, 0),
		OutputTokens:    resp.Usage.CompletionTokens,
		CacheReadTokens: cached,
	}
	if ch.Message.Content != nil {
		out.Message.Text = *ch.Message.Content
	}
	if len(ch.Message.ToolCalls) > 0 && ch.FinishReason != "length" {
		// One call per turn: extra parallel calls are dropped, and the history
		// we send back carries only the first, so ids stay consistent.
		tc := ch.Message.ToolCalls[0]
		out.Message.ToolCall = &llm.ToolCall{ID: tc.ID, Name: tc.Function.Name, Input: parseArgs(tc.Function.Arguments)}
	}
	// A reply cut off by the token limit may carry a truncated tool call; it is
	// dropped above so the loop treats the turn as no_tool_call.
	return out, nil
}

// send posts the request. Some models reject max_tokens and ask for
// max_completion_tokens; on that exact 400 the request is re-sent once with the
// other field, and the choice is remembered so later turns do not pay the retry.
func (p *provider) send(ctx context.Context, cr chatRequest) ([]byte, error) {
	encode := func() ([]byte, error) {
		if p.completionTokens.Load() {
			cr.MaxCompletionTokens, cr.MaxTokens = cr.MaxCompletionTokens+cr.MaxTokens, 0
		}
		b, err := json.Marshal(cr)
		if err != nil {
			return nil, fmt.Errorf("openai: encode request: %w", err)
		}
		return b, nil
	}
	body, err := encode()
	if err != nil {
		return nil, err
	}
	raw, err := p.post(ctx, body)
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusBadRequest && cr.MaxTokens > 0 &&
		strings.Contains(se.msg, "max_completion_tokens") {
		p.completionTokens.Store(true)
		if body, err = encode(); err != nil {
			return nil, err
		}
		return p.post(ctx, body)
	}
	return raw, err
}

// parseArgs turns the arguments string into a JSON value. Models sometimes
// emit invalid JSON; that is kept as a JSON string so the call still encodes,
// and the tool fails to decode it and reports the error back to the model.
func parseArgs(s string) json.RawMessage {
	if strings.TrimSpace(s) == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	b, _ := json.Marshal(s)
	return b
}

// formatArgs is the inverse of parseArgs for the history sent back.
func formatArgs(in json.RawMessage) string {
	if len(in) == 0 || in[0] == '"' { // empty, or invalid arguments kept as a string
		return "{}"
	}
	return string(in)
}

func toMessage(m llm.Message) (chatMessage, error) {
	switch m.Role {
	case llm.RoleUser:
		return chatMessage{Role: "user", Content: new(m.Text)}, nil
	case llm.RoleAssistant:
		cm := chatMessage{Role: "assistant"}
		if m.Text != "" || m.ToolCall == nil {
			cm.Content = new(m.Text)
		}
		if m.ToolCall != nil {
			var tc chatToolCall
			tc.ID, tc.Type = m.ToolCall.ID, "function"
			tc.Function.Name = m.ToolCall.Name
			tc.Function.Arguments = formatArgs(m.ToolCall.Input)
			cm.ToolCalls = []chatToolCall{tc}
		}
		return cm, nil
	case llm.RoleTool:
		if m.ToolResult == nil {
			return chatMessage{}, errors.New("openai: tool message without result")
		}
		return chatMessage{Role: "tool", ToolCallID: m.ToolResult.CallID, Content: new(m.ToolResult.Content)}, nil
	}
	return chatMessage{}, fmt.Errorf("openai: unknown role %q", m.Role)
}

// post sends body, retrying 429 and 5xx (and transport errors) with
// exponential backoff, and returns the response body of a 2xx.
func (p *provider) post(ctx context.Context, body []byte) ([]byte, error) {
	var lastErr error
	delay := p.backoff
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		raw, status, retryAfter, err := p.do(ctx, body)
		if err == nil && status/100 == 2 {
			return raw, nil
		}
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return nil, fmt.Errorf("openai: %w", ctx.Err())
			}
			lastErr = fmt.Errorf("openai: %w", err)
		case status == http.StatusTooManyRequests || status >= 500:
			lastErr = apiError(status, raw)
		default:
			return nil, apiError(status, raw) // not retryable
		}
		if attempt == maxAttempts {
			break
		}
		wait := delay
		if retryAfter > 0 {
			wait = min(retryAfter, maxRetryAfter)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("openai: %w", ctx.Err())
		case <-time.After(wait):
		}
		delay *= 2
	}
	return nil, lastErr
}

func (p *provider) do(ctx context.Context, body []byte) (raw []byte, status int, retryAfter time.Duration, err error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, 0, 0, err
	}
	r.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		r.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(r)
	if err != nil {
		return nil, 0, 0, scrub(err, p.apiKey)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err = io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return nil, 0, 0, scrub(err, p.apiKey)
	}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if secs, perr := strconv.Atoi(s); perr == nil && secs > 0 {
			retryAfter = time.Duration(secs) * time.Second
		}
	}
	return raw, resp.StatusCode, retryAfter, nil
}

// scrub makes sure a transport error can never echo the key.
func scrub(err error, key string) error {
	if key == "" || !strings.Contains(err.Error(), key) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), key, "[redacted]"))
}

// statusError is a non-2xx reply with the server's own message.
type statusError struct {
	status int
	msg    string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("openai: %d %s: %s", e.status, http.StatusText(e.status), e.msg)
}

// apiError formats a non-2xx reply with the server's own message.
func apiError(status int, raw []byte) error {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := ""
	if json.Unmarshal(raw, &e) == nil {
		msg = e.Error.Message
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	if len(msg) > maxErrBody {
		msg = msg[:maxErrBody] + "…"
	}
	return &statusError{status: status, msg: msg}
}
