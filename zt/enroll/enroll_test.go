package enroll

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFetchServerCertOverMLKEM1024(t *testing.T) {
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.TLS = &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	}
	server.StartTLS()
	defer server.Close()

	cert, err := FetchServerCert(server.URL)
	require.NoError(t, err)
	require.True(t, cert.Equal(server.Certificate()))
}
