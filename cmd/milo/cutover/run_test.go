package cutover

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The metrics client verifies the servers' certificate by the name given,
// and sends the token its file holds.
func TestMetricsClientSendsTheTokenFile(t *testing.T) {
	var got string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
	}))
	defer server.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	token := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(token, []byte("first\n"), 0o600))

	c, err := metricsFlags{serverName: "example.com", caFile: ca, tokenFile: token}.client()
	require.NoError(t, err)
	resp, err := c.Get(server.URL)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, "Bearer first", got)
}
