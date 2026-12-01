package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"ire/contract"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	demoTimeout = 10 * time.Second
	maxDemoBody = 64 << 10
)

// demoResult maps a probe status to the reviewer-facing check.
func demoResult(code int, checkedAt string) contract.CheckResult {
	status, severity, summary := statusWarn, severityWarn, fmt.Sprintf("Demo returned HTTP %d", code)

	switch {
	case code >= 200 && code < 400:
		status, severity, summary = statusPass, severityInfo, fmt.Sprintf("Demo responded %d", code)
	case code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusTooManyRequests:
		summary = fmt.Sprintf("Demo is alive but bot-walled (HTTP %d)", code)
	case code == http.StatusNotFound:
		summary = "Demo returned 404"
	}

	result := check("demo.probe", "Demo reachable", "demo", status, severity, summary, "Hardware projects may omit a demo; a warning asks the reviewer to open it.", checkedAt)
	result.Source = stringPtr("probe")

	return result
}

// privateIP reports addresses a browser on the public internet could not reach.
func privateIP(ip net.IP) bool {
	if ipv4 := ip.To4(); ipv4 != nil {
		ip = ipv4

		if ip[0] == 100 && ip[1]&0xc0 == 0x40 {
			return true
		}
	}

	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

// safeDemoHostAddresses resolves a hostname and rejects the whole answer if any address is unsafe.
func safeDemoHostAddresses(ctx context.Context, host string, lookup func(context.Context, string) ([]net.IPAddr, error)) ([]net.IPAddr, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)

	defer cancel()

	addresses, err := lookup(lookupCtx, host)
	if err != nil || len(addresses) == 0 {
		return nil, errors.New("demo host could not be resolved")
	}

	for _, address := range addresses {
		if privateIP(address.IP) {
			return nil, errors.New("do not probe hosts that resolve to private addresses")
		}
	}

	return addresses, nil
}

// safeDemoURL accepts only HTTPS hosts outside loopback, private and link-local ranges.
func safeDemoURL(ctx context.Context, raw string) (*url.URL, error) {
	return safeDemoURLWithLookup(ctx, raw, net.DefaultResolver.LookupIPAddr)
}

// safeDemoURLWithLookup validates every address a hostname can resolve to before probing it.
func safeDemoURLWithLookup(ctx context.Context, raw string, lookup func(context.Context, string) ([]net.IPAddr, error)) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return nil, errors.New("use an HTTPS URL without embedded credentials")
	}

	if port := parsed.Port(); port != "" && port != "443" {
		return nil, errors.New("only the default HTTPS port can be probed")
	}

	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return nil, errors.New("do not probe local hosts")
	}

	if ip := net.ParseIP(host); ip != nil {
		if privateIP(ip) {
			return nil, errors.New("do not probe private addresses")
		}

		return parsed, nil
	}

	if _, err := safeDemoHostAddresses(ctx, host, lookup); err != nil {
		return nil, err
	}

	return parsed, nil
}

// dialSafeDemo resolves once, validates the answer and connects directly to one checked IP.
func dialSafeDemo(ctx context.Context, network, address string, lookup func(context.Context, string) ([]net.IPAddr, error), dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" {
		return nil, errors.New("only public HTTPS targets can be probed")
	}

	if ip := net.ParseIP(host); ip != nil {
		if privateIP(ip) {
			return nil, errors.New("do not probe private addresses")
		}

		return dial(ctx, network, address)
	}

	addresses, err := safeDemoHostAddresses(ctx, host, lookup)
	if err != nil {
		return nil, err
	}

	var lastErr error

	for _, resolved := range addresses {
		connection, err := dial(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		if err == nil {
			return connection, nil
		}

		lastErr = err
	}

	return nil, lastErr
}

// safeDemoHTTPClient clones a standard transport with DNS-pinned dialing.
func safeDemoHTTPClient(client *http.Client) (*http.Client, bool) {
	if client == nil {
		return nil, false
	}

	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}

	base, ok := transport.(*http.Transport)
	//nolint:staticcheck // A legacy TLS dialer bypasses validated DNS dialing.
	if !ok || base.DialContext != nil || base.DialTLSContext != nil || base.DialTLS != nil {
		return nil, false
	}

	clone := *client
	pinned := base.Clone()
	pinned.Proxy = nil
	pinned.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialSafeDemo(ctx, network, address, net.DefaultResolver.LookupIPAddr, (&net.Dialer{}).DialContext)
	}
	clone.Transport = pinned

	return &clone, true
}

// demoChecks probes a public HTTPS demo only when its transport can pin validated DNS addresses.
func (a *ireApp) demoChecks(ctx context.Context, ship submissionRow) []contract.CheckResult {
	checkedAt := a.nowText()

	if strings.TrimSpace(ship.DemoURL) == "" {
		return []contract.CheckResult{
			check("demo.probe", "Demo reachable", "demo", statusSkip, severityInfo, "No demo URL", "The ship carries no demo URL to probe.", checkedAt),
		}
	}

	target, err := safeDemoURL(ctx, ship.DemoURL)
	if err != nil {
		return []contract.CheckResult{
			check("demo.probe", "Demo reachable", "demo", statusError, severityWarn, "Demo URL could not be probed", err.Error(), checkedAt),
		}
	}

	baseClient := a.client
	pinnedDNS := false

	if net.ParseIP(strings.TrimSuffix(target.Hostname(), ".")) == nil {
		var ok bool

		baseClient, ok = safeDemoHTTPClient(a.client)
		if !ok {
			return []contract.CheckResult{
				check("demo.probe", "Demo reachable", "demo", statusSkip, severityInfo, "Demo not probed by this runtime", "Open the demo manually; the outbound HTTP transport cannot pin its hostname to a validated address.", checkedAt),
			}
		}

		pinnedDNS = true
	}

	if baseClient == nil {
		baseClient = http.DefaultClient
	}

	client := *baseClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after too many demo redirects")
		}

		if _, err := safeDemoURL(req.Context(), req.URL.String()); err != nil {
			return err
		}

		if net.ParseIP(strings.TrimSuffix(req.URL.Hostname(), ".")) == nil && !pinnedDNS {
			return errors.New("cannot safely follow a demo redirect to a hostname")
		}

		return nil
	}
	requestCtx, cancel := context.WithTimeout(ctx, demoTimeout)

	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target.String(), nil)
	if err != nil {
		return []contract.CheckResult{
			check("demo.probe", "Demo reachable", "demo", statusError, severityWarn, "Demo URL could not be probed", err.Error(), checkedAt),
		}
	}

	req.Header.Set("Accept", "text/html")
	req.Header.Set("User-Agent", "half-life-ire")

	resp, err := client.Do(req)
	if err != nil {
		return []contract.CheckResult{
			check("demo.probe", "Demo reachable", "demo", statusWarn, severityWarn, "Demo did not respond", "Open the demo by hand; the probe could not reach it.", checkedAt),
		}
	}

	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDemoBody))

	return []contract.CheckResult{demoResult(resp.StatusCode, checkedAt)}
}
