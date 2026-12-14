package llm

import (
	"net"
	"net/url"
	"strings"
)

// SendsKeyInCleartext reports whether an API key sent to baseURL would travel
// unencrypted: the key is set, the scheme is http, and the host is not a
// loopback address. Loopback (localhost, 127.0.0.0/8, ::1) is exempt because a
// local vLLM or Ollama never leaves the machine. It returns the bare host
// (no scheme, port, path or userinfo) so callers can log it without leaking
// credentials embedded in the URL. An unparsable URL returns false; callers
// validate URLs separately.
func SendsKeyInCleartext(baseURL string, haveKey bool) (host string, insecure bool) {
	if !haveKey || baseURL == "" {
		return "", false
	}
	u, err := url.Parse(baseURL)
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return "", false
	}
	host = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return "", false
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return "", false
	}
	return host, true
}
