package storagemode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apiserver/pkg/server/options/encryptionconfig"
)

// A server's encryption config hash is the one the API server gives the
// config it loads, and a server without one says so.
func TestEncryptionConfigHash(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(config, []byte(`apiVersion: apiserver.config.k8s.io/v1
kind: EncryptionConfiguration
resources:
  - resources: [secrets]
    providers:
      - secretbox:
          keys:
            - name: key1
              secret: dGhpcnR5LXR3by1ieXRlLXNlY3JldC1rZXktZm9yLXQ=
      - identity: {}
`), 0o600))
	loaded, err := encryptionconfig.LoadEncryptionConfig(t.Context(), config, false, "test")
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		path    string
		reloads bool
		// want is the hash, or "" when hashing fails.
		want string
	}{
		"a config, hashed as upstream does": {path: config, want: loaded.EncryptionFileContentHash},
		"no config":                         {want: "none"},
		"a config that's missing":           {path: filepath.Join(dir, "missing.yaml")},
		"a config reloaded automatically":   {path: config, reloads: true, want: EncryptionConfigReloads},
	} {
		t.Run(name, func(t *testing.T) {
			hash, err := EncryptionConfigHash(tc.path, tc.reloads)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, hash)
		})
	}
}
