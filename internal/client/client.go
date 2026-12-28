package client

import (
	"errors"
	"net/http"
	"time"
)

// ErrNotFound is returned when a requested resource does not exist.
var ErrNotFound = errors.New("not found")

// defaultHTTPTimeout is applied to all client HTTP connections.
const defaultHTTPTimeout = 30 * time.Second

func newHTTPClient(timeout time.Duration) *http.Client {
	hc := &http.Client{Timeout: timeout, CheckRedirect: blockCrossHostRedirect}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		hc.Transport = base.Clone()
	}
	return hc
}

func blockCrossHostRedirect(req *http.Request, via []*http.Request) error {
	const maxRedirects = 10
	if len(via) >= maxRedirects {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && (req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme) {
		return http.ErrUseLastResponse
	}
	return nil
}
