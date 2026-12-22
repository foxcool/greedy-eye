package anchor

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTransport_TrustsTheAnchorForItselfOnly: the host verifies through the
// returned transport and through nothing else in the process.
func TestTransport_TrustsTheAnchorForItselfOnly(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	rt, err := Transport(root)
	require.NoError(t, err)
	resp, err := (&http.Client{Transport: rt}).Get(srv.URL)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	_, err = (&http.Client{}).Get(srv.URL) //nolint:bodyclose // the request must fail
	require.Error(t, err)
	assert.Contains(t, err.Error(), "certificate")
}

func TestTransport_RefusesTextWithNoCertificate(t *testing.T) {
	for _, text := range []string{"", "not a certificate"} {
		_, err := Transport([]byte(text))
		assert.ErrorIs(t, err, ErrNoCertificate)
	}
}
