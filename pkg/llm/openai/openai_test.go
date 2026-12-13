package openai_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aayushsss1/tidewatch/pkg/llm"
	"github.com/aayushsss1/tidewatch/pkg/llm/openai"
)

const (
	toolQuery = "query"
	toolEnd   = "no_action"
)

// server replays handlers in order (the last one repeats) and records requests.
type server struct {
	mu     sync.Mutex
	bodies []map[string]any
	auth   []string
	hits   int
	srv    *httptest.Server
}

type reply struct {
	status int
	body   string
	header map[string]string
}

func ok(body string) reply { return reply{status: 200, body: body} }

func newServer(t *testing.T, replies ...reply) *server {
	t.Helper()
	s := &server{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		b := map[string]any{}
		if err := json.Unmarshal(raw, &b); err != nil {
			t.Errorf("bad request json: %v", err)
		}
		s.mu.Lock()
		s.bodies = append(s.bodies, b)
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		rp := replies[min(s.hits, len(replies)-1)]
		s.hits++
		s.mu.Unlock()
		for k, v := range rp.header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rp.status)
		_, _ = w.Write([]byte(rp.body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *server) provider(key string) llm.Provider {
	return openai.New(key, "test-model", openai.WithBaseURL(s.srv.URL+"/v1/"), openai.WithRetryBackoff(time.Millisecond))
}

func toolReply(id, name, args string, in, out int) string {
	a, _ := json.Marshal(args)
	return `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"` + id +
		`","type":"function","function":{"name":"` + name + `","arguments":` + string(a) + `}}]},` +
		`"finish_reason":"tool_calls"}],` +
		`"usage":{"prompt_tokens":` + itoa(in) + `,"completion_tokens":` + itoa(out) + `}}`
}

func textReply(text string, in, out int) string {
	b, _ := json.Marshal(text)
	return `{"choices":[{"message":{"role":"assistant","content":` + string(b) + `},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":` + itoa(in) + `,"completion_tokens":` + itoa(out) + `}}`
}

func userReq() llm.TurnRequest {
	return llm.TurnRequest{Messages: []llm.Message{{Role: llm.RoleUser, Text: "x"}}}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

type tool struct {
	name     string
	terminal bool
	got      []string
}

func (f *tool) Def() llm.ToolDef {
	return llm.ToolDef{Name: f.name, Description: "d " + f.name,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}
}
func (f *tool) Terminal() bool { return f.terminal }
func (f *tool) Run(_ context.Context, in json.RawMessage) (string, error) {
	f.got = append(f.got, string(in))
	var v struct{ Q string }
	if err := json.Unmarshal(in, &v); err != nil {
		return "", err
	}
	return "result for " + v.Q, nil
}

var lim = llm.Limits{MaxToolCalls: 5, MaxTokens: 100000}

func TestRun_ToolCallRoundTripAndUsage(t *testing.T) {
	s := newServer(t,
		ok(toolReply("call_1", toolQuery, `{"q":"up"}`, 100, 10)),
		ok(toolReply("call_2", toolEnd, `{"q":"done"}`, 150, 20)))
	p := s.provider("sk-secret")
	q, end := &tool{name: toolQuery}, &tool{name: toolEnd, terminal: true}
	out, trace, err := llm.Run(context.Background(), p, "be careful", "go", []llm.Tool{q, end}, lim)
	if err != nil || out.Exit != llm.ExitTerminal || out.Final.ID != "call_2" || len(trace) != 1 {
		t.Fatalf("out=%+v trace=%v err=%v", out, trace, err)
	}
	if out.InputTokens != 250 || out.OutputTokens != 30 {
		t.Fatalf("tokens = %d/%d", out.InputTokens, out.OutputTokens)
	}
	if len(q.got) != 1 || q.got[0] != `{"q":"up"}` || len(end.got) != 0 {
		t.Fatalf("runs q=%v end=%v", q.got, end.got)
	}
	if s.auth[0] != "Bearer sk-secret" {
		t.Fatalf("auth = %q", s.auth[0])
	}

	b := s.bodies[0]
	if b["model"] != "test-model" || b["tool_choice"] != "auto" || b["max_tokens"] == nil {
		t.Fatalf("body = %v", b)
	}
	msgs := b["messages"].([]any)
	if m := msgs[0].(map[string]any); m["role"] != "system" || m["content"] != "be careful" {
		t.Fatalf("system = %v", m)
	}
	fn := b["tools"].([]any)[0].(map[string]any)
	f := fn["function"].(map[string]any)
	if fn["type"] != "function" || f["name"] != toolQuery || f["description"] != "d query" ||
		f["parameters"].(map[string]any)["type"] != "object" {
		t.Fatalf("tool = %v", fn)
	}

	// Second request carries the assistant tool call and the tool result.
	msgs = s.bodies[1]["messages"].([]any)
	asst := msgs[2].(map[string]any)
	tc := asst["tool_calls"].([]any)[0].(map[string]any)
	if asst["role"] != "assistant" || asst["content"] != nil || tc["id"] != "call_1" || tc["type"] != "function" ||
		tc["function"].(map[string]any)["arguments"] != `{"q":"up"}` {
		t.Fatalf("assistant = %v", asst)
	}
	tr := msgs[3].(map[string]any)
	if tr["role"] != "tool" || tr["tool_call_id"] != "call_1" ||
		!strings.Contains(tr["content"].(string), "result for up") {
		t.Fatalf("tool msg = %v", tr)
	}
}

func TestTurn_MultipleToolCallsKeepsFirst(t *testing.T) {
	s := newServer(t, ok(`{"choices":[{"message":{"content":"two","tool_calls":[
{"id":"a","type":"function","function":{"name":"query","arguments":"{\"q\":\"1\"}"}},
{"id":"b","type":"function","function":{"name":"query","arguments":"{\"q\":\"2\"}"}}]},"finish_reason":"tool_calls"}],
"usage":{"prompt_tokens":5,"completion_tokens":6}}`))
	resp, err := s.provider("").Turn(context.Background(), llm.TurnRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "x"}}, Tools: []llm.ToolDef{(&tool{name: toolQuery}).Def()}})
	if err != nil {
		t.Fatal(err)
	}
	tc := resp.Message.ToolCall
	if tc == nil || tc.ID != "a" || string(tc.Input) != `{"q":"1"}` || resp.Message.Text != "two" ||
		resp.InputTokens != 5 || resp.OutputTokens != 6 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestRun_TextOnlyReplyIsNudgedThenNoToolCall(t *testing.T) {
	s := newServer(t, ok(textReply("I think all is fine", 10, 5)))
	out, _, err := llm.Run(context.Background(), s.provider(""), "sys", "go",
		[]llm.Tool{&tool{name: toolEnd, terminal: true}}, lim)
	if err != nil || out.Exit != llm.ExitNoToolCall || s.hits != 2 {
		t.Fatalf("out=%+v hits=%d err=%v", out, s.hits, err)
	}
	last := s.bodies[1]["messages"].([]any)
	if m := last[len(last)-1].(map[string]any); m["role"] != "user" || m["content"] != llm.NudgeText {
		t.Fatalf("nudge = %v", m)
	}
}

func TestRun_MalformedArgumentsBecomeToolError(t *testing.T) {
	s := newServer(t,
		ok(toolReply("c1", toolQuery, `{"q": "unterminated`, 1, 1)),
		ok(toolReply("c2", toolEnd, ``, 1, 1)))
	q := &tool{name: toolQuery}
	out, trace, err := llm.Run(context.Background(), s.provider(""), "sys", "go",
		[]llm.Tool{q, &tool{name: toolEnd, terminal: true}}, lim)
	if err != nil || out.Exit != llm.ExitTerminal || len(trace) != 1 {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if string(out.Final.Input) != `{}` {
		t.Fatalf("empty arguments = %q, want {}", out.Final.Input)
	}
	msgs := s.bodies[1]["messages"].([]any)
	asst := msgs[2].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if asst["function"].(map[string]any)["arguments"] != `{}` {
		t.Fatalf("history arguments = %v", asst)
	}
	if tr := msgs[3].(map[string]any); !strings.Contains(tr["content"].(string), "cannot unmarshal") {
		t.Fatalf("tool result = %v", tr)
	}
}

func TestTurn_LengthDropsToolCall(t *testing.T) {
	s := newServer(t, ok(`{"choices":[{"message":{"content":"cut","tool_calls":[
{"id":"a","type":"function","function":{"name":"query","arguments":"{\"q\":"}}]},
"finish_reason":"length"}],"usage":{}}`))
	resp, err := s.provider("").Turn(context.Background(), userReq())
	if err != nil || resp.Message.ToolCall != nil || resp.Message.Text != "cut" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestTurn_NoKeySendsNoAuthorization(t *testing.T) {
	s := newServer(t, ok(textReply("hi", 1, 1)))
	if _, err := s.provider("").Turn(context.Background(), userReq()); err != nil {
		t.Fatal(err)
	}
	if s.auth[0] != "" {
		t.Fatalf("Authorization = %q, want none", s.auth[0])
	}
}

func TestTurn_RetriesRateLimitThenSucceeds(t *testing.T) {
	s := newServer(t,
		reply{status: 429, body: `{"error":{"message":"slow down"}}`, header: map[string]string{"Retry-After": "0"}},
		reply{status: 503, body: `oops`},
		ok(textReply("fine", 3, 4)))
	resp, err := s.provider("").Turn(context.Background(), userReq())
	if err != nil || resp.Message.Text != "fine" || s.hits != 3 {
		t.Fatalf("resp=%+v hits=%d err=%v", resp, s.hits, err)
	}
}

func TestTurn_GivesUpAfterRetries(t *testing.T) {
	s := newServer(t, reply{status: 500, body: `{"error":{"message":"boom"}}`})
	_, err := s.provider("").Turn(context.Background(), userReq())
	if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "boom") || s.hits != 3 {
		t.Fatalf("err=%v hits=%d", err, s.hits)
	}
}

func TestTurn_BadRequestIsNotRetriedAndNeverLeaksKey(t *testing.T) {
	s := newServer(t, reply{status: 400, body: `{"error":{"message":"model does not support tools"}}`})
	_, err := s.provider("sk-secret").Turn(context.Background(), userReq())
	if err == nil || !strings.Contains(err.Error(), "400") || strings.Contains(err.Error(), "sk-secret") ||
		!strings.Contains(err.Error(), "model does not support tools") || s.hits != 1 {
		t.Fatalf("err=%v hits=%d", err, s.hits)
	}
	// The loop reports a provider error rather than swallowing it.
	out, _, err := llm.Run(context.Background(), s.provider(""), "s", "b", nil, lim)
	if err == nil || out.Exit != llm.ExitProviderError {
		t.Fatalf("out=%+v err=%v", out, err)
	}
}

func TestTurn_ContextCancelStopsRetries(t *testing.T) {
	s := newServer(t, reply{status: 429, body: `{}`, header: map[string]string{"Retry-After": "30"}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := s.provider("").Turn(ctx, userReq())
	if err == nil || ctx.Err() == nil {
		t.Fatalf("err=%v", err)
	}
}

func TestName(t *testing.T) {
	p := openai.New("", "m")
	if p.Name() != "openai" || p.Model() != "m" {
		t.Fatal(p.Name(), p.Model())
	}
}

func TestTurn_SwitchesToMaxCompletionTokensWhenRejected(t *testing.T) {
	s := newServer(t,
		reply{status: 400, body: `{"error":{"message":"Unsupported parameter 'max_tokens', use 'max_completion_tokens'."}}`},
		ok(textReply("hi", 1, 1)),
	)
	p := s.provider("")
	req := userReq()
	req.MaxTokens = 123
	if _, err := p.Turn(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if s.hits != 2 || s.bodies[0]["max_tokens"] != float64(123) || s.bodies[1]["max_completion_tokens"] != float64(123) ||
		s.bodies[1]["max_tokens"] != nil {
		t.Fatalf("hits=%d bodies=%v", s.hits, s.bodies)
	}
	// The choice is remembered: the next turn goes straight to max_completion_tokens.
	if _, err := p.Turn(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if s.hits != 3 || s.bodies[2]["max_completion_tokens"] != float64(123) || s.bodies[2]["max_tokens"] != nil {
		t.Fatalf("hits=%d bodies=%v", s.hits, s.bodies)
	}
}

func TestTurn_CachedPromptTokensAreSplitOut(t *testing.T) {
	s := newServer(t, ok(`{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],
"usage":{"prompt_tokens":1000,"completion_tokens":6,"prompt_tokens_details":{"cached_tokens":800}}}`))
	resp, err := s.provider("").Turn(context.Background(), llm.TurnRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	// prompt_tokens includes the cached ones; they must not be counted twice.
	if resp.InputTokens != 200 || resp.CacheReadTokens != 800 || resp.CacheWriteTokens != 0 || resp.OutputTokens != 6 {
		t.Fatalf("resp = %+v", resp)
	}
}
