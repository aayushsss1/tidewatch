package llm

import "testing"

const exampleHost = "llm.example.com"

func TestSendsKeyInCleartext(t *testing.T) {
	cases := []struct {
		name     string
		url      string
		haveKey  bool
		wantHost string
		want     bool
	}{
		{"remote http with key", "http://" + exampleHost + ":8000/v1", true, exampleHost, true},
		{"remote http no key", "http://" + exampleHost + "/v1", false, "", false},
		{"https with key", "https://api.openai.com/v1", true, "", false},
		{"HTTP scheme is case-insensitive", "HTTP://" + exampleHost + "/v1", true, exampleHost, true},
		{"localhost", "http://localhost:11434/v1", true, "", false},
		{"localhost trailing dot", "http://localhost.:11434/v1", true, "", false},
		{"loopback v4", "http://127.0.0.1:8000/v1", true, "", false},
		{"loopback v4 range", "http://127.5.6.7/v1", true, "", false},
		{"loopback v6", "http://[::1]:8000/v1", true, "", false},
		{"private IP is not loopback", "http://10.0.0.5:8000/v1", true, "10.0.0.5", true},
		{"cluster service is not loopback", "http://vllm.llm.svc:8000/v1", true, "vllm.llm.svc", true},
		{"credentials in URL are not returned", "http://user:pw@llm.example.com/v1", true, exampleHost, true},
		{"empty URL", "", true, "", false},
		{"unparsable URL", "http://[bad", true, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host, got := SendsKeyInCleartext(c.url, c.haveKey)
			if got != c.want || host != c.wantHost {
				t.Fatalf("SendsKeyInCleartext(%q, %v) = (%q, %v), want (%q, %v)", c.url, c.haveKey, host, got, c.wantHost, c.want)
			}
		})
	}
}
