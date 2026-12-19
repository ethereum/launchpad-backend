package main

import (
	"errors"
	"net"
	"net/http"
	"time"
)

// errCrossOriginRedirect is returned for a redirect to another scheme or host.
var errCrossOriginRedirect = errors.New("refusing redirect to a different origin")

// newHTTPClient returns a client for the beacon and execution nodes.
//
// Go copies request headers onto redirected requests. It drops Authorization
// and Cookie only when the new host is neither the original nor a subdomain
// of it, and keeps them on a switch to http://. Our headers carry API keys,
// so the client follows redirects only within the original scheme and host.
//
// The transport matches go-eth2-client's default.
func newHTTPClient(dialTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   dialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:        64,
			MaxConnsPerHost:     64,
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     600 * time.Second,
		},
		CheckRedirect: sameOriginRedirects,
	}
}

// sameOriginRedirects allows up to 10 redirects, as Go's default does, but
// only to the scheme and host of the first request.
func sameOriginRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	first := via[0].URL
	if req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		return errCrossOriginRedirect
	}
	return nil
}
