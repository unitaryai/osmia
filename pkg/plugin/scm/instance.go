package scm

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ErrInvalidPullRequestURL reports a request URL the backend cannot resolve.
var ErrInvalidPullRequestURL = errors.New("invalid pull request url")

// InstanceProvider exposes the backend's configured API URL.
type InstanceProvider interface {
	BaseURL() string
}

// Instance identifies a backend by the scheme, host, port and path of its API URL.
func Instance(backend Backend) string {
	provider, ok := backend.(InstanceProvider)
	if !ok {
		return ""
	}
	u, err := url.Parse(provider.BaseURL())
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	defaultPort := (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80")
	if port != "" && !defaultPort {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/")
}

// HTTPStatusError is an unsuccessful SCM HTTP response.
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("unexpected status %d", e.StatusCode)
}
