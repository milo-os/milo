package agreements

import (
	"testing"

	"github.com/stretchr/testify/require"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/component-base/featuregate"
	ctrl "sigs.k8s.io/controller-runtime"

	"go.miloapis.com/milo/pkg/features"
)

// untouchedManager panics on any call, so a setup that registers anything
// with it fails the test.
type untouchedManager struct {
	ctrl.Manager
}

func TestSetupWithManagerIfEnabled_OffByDefault(t *testing.T) {
	require.False(t, utilfeature.DefaultFeatureGate.Enabled(features.Agreements), "the Agreements feature gate must default to disabled")

	enabled, err := SetupWithManagerIfEnabled(untouchedManager{}, utilfeature.DefaultFeatureGate)
	require.NoError(t, err)
	require.False(t, enabled, "the agreements controllers were registered with the gate off")
}

// enabledGates returns a feature gate with Agreements enabled, for tests that
// run the controllers.
func enabledGates(t *testing.T) featuregate.FeatureGate {
	t.Helper()
	gates := featuregate.NewFeatureGate()
	require.NoError(t, gates.Add(map[featuregate.Feature]featuregate.FeatureSpec{
		features.Agreements: {Default: false, PreRelease: featuregate.Alpha},
	}))
	require.NoError(t, gates.Set(string(features.Agreements)+"=true"))
	return gates
}
