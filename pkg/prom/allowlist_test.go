package prom

import (
	"errors"
	"testing"
)

func TestAllowlist(t *testing.T) {
	list, err := ParseAllowlist("http://prom.monitoring.svc:9090, https://Metrics.example.com/prom/ ,http://plain")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		url   string
		allow bool
	}{
		{"http://prom.monitoring.svc:9090", true},
		{"http://prom.monitoring.svc:9090/", true},
		{"http://PROM.monitoring.svc:9090/api", true},
		{"http://prom.monitoring.svc:9091", false},  // other port
		{"http://prom.monitoring.svc", false},       // default port 80 is not 9090
		{"https://prom.monitoring.svc:9090", false}, // other scheme
		{"http://prom.monitoring.svc.evil.com:9090", false},
		{"http://prom.monitoring.svc:9090@evil.com", false},
		{"http://user:pw@prom.monitoring.svc:9090", false}, // userinfo
		{"http://prom.monitoring.svc:9090%40evil.com", false},
		{"https://metrics.example.com/prom", true},
		{"https://metrics.example.com/prom/x/y", true},
		{"https://metrics.example.com:443/prom", true},    // default port
		{"https://metrics.example.com/prometheus", false}, // not a segment boundary
		{"https://metrics.example.com/", false},
		{"https://metrics.example.com/prom/../admin", false},
		{"https://metrics.example.com/prom/%2e%2e/admin", false},
		{"http://plain", true},
		{"http://plain:80/anything", true},
		{"http://plain.evil.com", false},
		{"ftp://plain", false},
		{"not a url", false},
		{"", false},
	}
	for _, c := range cases {
		err := list.Check(c.url)
		if c.allow && err != nil {
			t.Errorf("Check(%q) = %v, want allowed", c.url, err)
		}
		if !c.allow && !errors.Is(err, ErrURLNotAllowed) {
			t.Errorf("Check(%q) = %v, want ErrURLNotAllowed", c.url, err)
		}
	}
}

func TestAllowlistEmptyAllowsAll(t *testing.T) {
	list, err := ParseAllowlist(" , ")
	if err != nil || list != nil {
		t.Fatalf("ParseAllowlist(empty) = %v, %v", list, err)
	}
	if err := list.Check("http://anything.example"); err != nil {
		t.Fatal(err)
	}
	if list.Len() != 0 {
		t.Fatal("nil list must report 0 entries")
	}
}

func TestParseAllowlistRejectsBadEntries(t *testing.T) {
	for _, bad := range []string{"prom:9090", "ftp://x", "http://u:p@x", "http://"} {
		if _, err := ParseAllowlist(bad); err == nil {
			t.Errorf("ParseAllowlist(%q) succeeded, want an error", bad)
		}
	}
}
