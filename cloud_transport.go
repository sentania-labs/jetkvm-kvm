package kvm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"sync/atomic"

	"github.com/coreos/go-oidc/v3/oidc"
)

// The extra CA file is read when the app starts. A pairing stores a CA while the app runs,
// and the enrollment and the cloud connection that follow need it at once. Until the next
// start the requests to the cloud and to its OIDC issuer then use a transport of their own.
// http.DefaultTransport cannot be changed while requests use it.
var pairedCloudTransport atomic.Pointer[http.Transport]

// cloudTransport is the transport for requests to the cloud. nil is http.DefaultTransport,
// as for any http.Client.
func cloudTransport() http.RoundTripper {
	if transport := pairedCloudTransport.Load(); transport != nil {
		return transport
	}
	return nil
}

// withCloudTransport makes the OIDC library use the transport of the cloud.
func withCloudTransport(ctx context.Context) context.Context {
	if transport := cloudTransport(); transport != nil {
		return oidc.ClientContext(ctx, &http.Client{Transport: transport})
	}
	return ctx
}

// cloudWebsocketClient is the client for the connection to the cloud. nil is the default one.
func cloudWebsocketClient() *http.Client {
	if transport := cloudTransport(); transport != nil {
		return &http.Client{Transport: transport, Timeout: http.DefaultClient.Timeout}
	}
	return nil
}

// transportWithRoots is http.DefaultTransport with other roots.
func transportWithRoots(pool *x509.CertPool) *http.Transport {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.RootCAs = pool
	return transport
}
