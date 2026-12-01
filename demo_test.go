package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
)

// TestDemoChecksSkipsMissingURL covers the no-demo path.
func TestDemoChecksSkipsMissingURL(t *testing.T) {
	application := newTestApp(t)

	if checks := application.demoChecks(t.Context(), submissionRow{
		ID: "sub_fixture_1",
	}); len(checks) != 1 || checks[0].Status != statusSkip {
		t.Fatalf("checks = %+v", checks)
	}
}

// TestDemoResult covers the status mapping without a public TLS host.
func TestDemoResult(t *testing.T) {
	if pass := demoResult(http.StatusOK, "now"); pass.Status != statusPass || pass.Source == nil || *pass.Source != "probe" {
		t.Fatalf("200 = %+v", pass)
	}

	if blocked := demoResult(http.StatusForbidden, "now"); blocked.Status != statusWarn || blocked.Severity != severityWarn {
		t.Fatalf("403 = %+v", blocked)
	}

	if missing := demoResult(http.StatusNotFound, "now"); missing.Status != statusWarn {
		t.Fatalf("404 = %+v", missing)
	}
}

// TestSafeDemoURL rejects local, credentialed, non-HTTPS and non-default-port targets.
func TestSafeDemoURL(t *testing.T) {
	for _, value := range []string{
		"http://example.com",
		"https://localhost/demo",
		"https://localhost./demo",
		"https://127.0.0.1/demo",
		"https://192.168.1.2/demo",
		"https://100.100.100.200/demo",
		"https://user:pass@example.com/demo",
		"https://example.com:8443/demo",
	} {
		if _, err := safeDemoURL(context.Background(), value); err == nil {
			t.Errorf("%s was accepted", value)
		}
	}

	lookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}

	if _, err := safeDemoURLWithLookup(context.Background(), "https://example.com/demo", lookup); err != nil {
		t.Errorf("public URL rejected: %v", err)
	}

	if _, err := safeDemoURLWithLookup(context.Background(), "https://example.com/demo", func(context.Context, string) ([]net.IPAddr, error) {
		return nil, errors.New("lookup failed")
	}); err == nil {
		t.Error("unresolvable host was accepted")
	}

	if _, err := safeDemoURLWithLookup(context.Background(), "https://example.com/demo", func(context.Context, string) ([]net.IPAddr, error) {
		return nil, nil
	}); err == nil {
		t.Error("host with no addresses was accepted")
	}

	if _, err := safeDemoURLWithLookup(context.Background(), "https://example.com/demo", func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("127.0.0.1")}}, nil
	}); err == nil {
		t.Error("host with a private address was accepted")
	}
}

// TestDialSafeDemoPinsTheValidatedAddress connects to the IP returned by the guarded lookup.
func TestDialSafeDemoPinsTheValidatedAddress(t *testing.T) {
	var attempted string

	dialErr := errors.New("test dial")
	lookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}
	dial := func(_ context.Context, _, address string) (net.Conn, error) {
		attempted = address
		return nil, dialErr
	}

	if _, err := dialSafeDemo(context.Background(), "tcp", "example.com:443", lookup, dial); !errors.Is(err, dialErr) {
		t.Fatalf("dial error = %v, want %v", err, dialErr)
	}

	if attempted != "8.8.8.8:443" {
		t.Fatalf("dial address = %q, want checked IP", attempted)
	}
}

// TestDialSafeDemoRejectsPrivateDNSBeforeDial covers addresses that become unsafe after URL validation.
func TestDialSafeDemoRejectsPrivateDNSBeforeDial(t *testing.T) {
	var dialed bool

	lookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	dial := func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("unexpected dial")
	}

	if _, err := dialSafeDemo(context.Background(), "tcp", "example.com:443", lookup, dial); err == nil {
		t.Fatal("private address was dialed")
	}

	if dialed {
		t.Fatal("dialer ran for a private address")
	}
}

// TestSafeDemoHTTPClientRejectsCustomDialers ensures unsupported transports never probe hostnames.
func TestSafeDemoHTTPClientRejectsCustomDialers(t *testing.T) {
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("unused")
			},
		},
	}

	if _, ok := safeDemoHTTPClient(client); ok {
		t.Fatal("custom dialer was accepted for hostname probing")
	}

	tlsClient := &http.Client{
		Transport: &http.Transport{
			//nolint:staticcheck // Simulates a legacy dialer that bypasses DNS pinning.
			DialTLS: func(string, string) (net.Conn, error) {
				return nil, errors.New("unused")
			},
		},
	}

	if _, ok := safeDemoHTTPClient(tlsClient); ok {
		t.Fatal("custom TLS dialer was accepted for hostname probing")
	}
}
