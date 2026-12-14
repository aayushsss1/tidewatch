package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// deadlineReader records the deadline of the context its Get receives.
type deadlineReader struct {
	client.Reader
	deadline time.Time
	ok       bool
}

func (r *deadlineReader) Get(ctx context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	r.deadline, r.ok = ctx.Deadline()
	return context.DeadlineExceeded
}

func TestWebhookURL_LookupHasTenSecondTimeout(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "tidewatch-system")
	r := &deadlineReader{}
	start := time.Now()
	if got := webhookURL(r, "slack"); got != "" {
		t.Fatalf("url = %q after a failed read", got)
	}
	if !r.ok || r.deadline.Sub(start) > 10*time.Second+time.Second {
		t.Fatalf("lookup context deadline = %v (set=%v), want about 10s", r.deadline.Sub(start), r.ok)
	}
}

func TestNewProvider(t *testing.T) {
	t.Setenv(apiKeyEnv, "")
	if p := newProvider(providerNone, "m", ""); p != nil {
		t.Errorf("none = %v", p)
	}
	if p := newProvider("bogus", "m", ""); p != nil {
		t.Errorf("unknown = %v", p)
	}
	if p := newProvider(providerAnthropic, "m", ""); p != nil {
		t.Errorf("anthropic without a key = %v, want nil", p)
	}
	// The openai provider needs no key: local servers usually have none.
	p := newProvider(providerOpenAI, "qwen3:32b", "http://ollama.ollama:11434/v1")
	if p == nil || p.Name() != "openai" || p.Model() != "qwen3:32b" {
		t.Errorf("openai = %v", p)
	}
}

func TestValidateWebhookURL(t *testing.T) {
	const tok = "SENTINELTOKEN"
	good := "https://hooks.slack.com/services/T0/B0/" + tok
	for _, in := range []string{good, good + "\n", "  " + good + " \r\n"} {
		got, err := validateWebhookURL(in)
		if err != nil || got != good {
			t.Errorf("validateWebhookURL(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{
		"", "  \n", "http://hooks.slack.com/services/" + tok, "https:///services/" + tok,
		"hooks.slack.com/services/" + tok, "https://hooks.slack.com/\x7f/" + tok,
		"https://host/ a b/" + tok + "\x00",
	} {
		_, err := validateWebhookURL(in)
		if err == nil {
			t.Errorf("validateWebhookURL(%q) should fail", in)
		} else if strings.Contains(err.Error(), tok) {
			t.Errorf("error leaks the URL: %v", err)
		}
	}
}
