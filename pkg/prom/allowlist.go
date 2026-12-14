package prom

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
)

// ErrURLNotAllowed is returned for a Prometheus URL the operator's allowlist
// does not permit. Callers use errors.Is to report it without echoing details.
var ErrURLNotAllowed = errors.New("prometheus URL is not allowed by the operator allowlist")

type allowEntry struct {
	scheme, host, port, path string
}

// Allowlist restricts which Prometheus URLs the operator may contact. The nil
// Allowlist allows every URL.
type Allowlist struct {
	entries []allowEntry
}

// ParseAllowlist parses a comma-separated list of URLs. An empty list returns
// a nil Allowlist, which allows everything.
func ParseAllowlist(csv string) (*Allowlist, error) {
	var a Allowlist
	for raw := range strings.SplitSeq(csv, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		e, err := parseURL(raw)
		if err != nil {
			return nil, fmt.Errorf("allowed Prometheus URL %q: %w", raw, err)
		}
		a.entries = append(a.entries, e)
	}
	if len(a.entries) == 0 {
		return nil, nil
	}
	return &a, nil
}

// Len is the number of allowed URLs; a nil Allowlist has none (and allows all).
func (a *Allowlist) Len() int {
	if a == nil {
		return 0
	}
	return len(a.entries)
}

// Check returns ErrURLNotAllowed unless raw matches an entry: same scheme,
// same host and port (host compared case-insensitively, default ports
// normalized), and a path equal to or below the entry's path on a segment
// boundary. URLs with userinfo are never allowed once a list is configured.
func (a *Allowlist) Check(raw string) error {
	if a == nil {
		return nil
	}
	c, err := parseURL(raw)
	if err != nil {
		return ErrURLNotAllowed
	}
	for _, e := range a.entries {
		if e.scheme != c.scheme || e.host != c.host || e.port != c.port {
			continue
		}
		if e.path == "" || c.path == e.path || strings.HasPrefix(c.path, e.path+"/") {
			return nil
		}
	}
	return ErrURLNotAllowed
}

func parseURL(raw string) (allowEntry, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return allowEntry{}, err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return allowEntry{}, errors.New("scheme must be http or https")
	}
	if u.User != nil {
		return allowEntry{}, errors.New("userinfo is not allowed")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return allowEntry{}, errors.New("missing host")
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	p := ""
	if u.Path != "" {
		// Clean resolves "." and ".." on the decoded path, so "/prom/../admin"
		// cannot pass for a URL under "/prom".
		p = path.Clean("/" + u.Path)
		if p == "/" {
			p = ""
		}
	}
	return allowEntry{scheme: scheme, host: host, port: port, path: p}, nil
}
