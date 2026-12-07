package callback

import (
	"fmt"
	"net/url"
	"strings"
)

// URLPolicy decides which callback URLs Osmia may send to. A callback URL
// comes with the task, so without it anyone who can submit a task could make
// the controller send requests, signed with the shared secret, to any address
// it can reach, including ones inside the cluster.
type URLPolicy struct {
	allowedHosts      map[string]struct{}
	allowInsecureHTTP bool
}

// NewURLPolicy returns a policy that allows https URLs whose host is one of
// allowedHosts, compared without regard to case, on any port. With
// allowInsecureHTTP, http URLs are allowed as well; that is meant for local
// testing only. An empty allowedHosts allows nothing.
func NewURLPolicy(allowedHosts []string, allowInsecureHTTP bool) URLPolicy {
	hosts := make(map[string]struct{}, len(allowedHosts))
	for _, host := range allowedHosts {
		hosts[strings.ToLower(strings.TrimSpace(host))] = struct{}{}
	}
	return URLPolicy{allowedHosts: hosts, allowInsecureHTTP: allowInsecureHTTP}
}

// Check returns an error saying why rawURL is not allowed, or nil.
func (p URLPolicy) Check(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		// The parse error quotes the URL, which can carry a token.
		return fmt.Errorf("callback URL is not a valid URL: %w", withoutURL(err))
	}
	if err := p.checkScheme(u.Scheme); err != nil {
		return err
	}
	if u.User != nil {
		return fmt.Errorf("callback URL must not contain credentials")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("callback URL has no host")
	}
	if _, ok := p.allowedHosts[host]; !ok {
		return fmt.Errorf("callback host %q is not in callbacks.allowed_hosts", host)
	}
	return nil
}

func (p URLPolicy) checkScheme(scheme string) error {
	switch {
	case scheme == "https":
		return nil
	case scheme == "http" && p.allowInsecureHTTP:
		return nil
	case scheme == "http":
		return fmt.Errorf("callback URL must use https; http is allowed only with callbacks.allow_insecure_http")
	default:
		return fmt.Errorf("callback URL scheme %q is not https", scheme)
	}
}
