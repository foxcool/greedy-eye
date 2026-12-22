// Package anchor builds a transport that trusts one more certificate authority
// than the system does, for the hosts whose chain ends in a root no standard
// store ships.
//
// The authority is trusted by the returned transport alone. Adding it to the
// process-wide pool would make every outbound connection of the service accept
// certificates from it, a far larger claim than "this one host can be verified".
package anchor

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
)

// ErrNoCertificate reports a PEM text with no certificate in it.
var ErrNoCertificate = errors.New("root CA holds no usable certificate")

// Transport returns a copy of the default transport that verifies hosts against
// the system pool plus the certificates in rootPEM.
func Transport(rootPEM []byte) (http.RoundTripper, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(rootPEM) {
		return nil, ErrNoCertificate
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return t, nil
}
