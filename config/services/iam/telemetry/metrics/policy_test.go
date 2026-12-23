package metrics

import (
	"os"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/ext"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// The parts of a ResourceMetricsPolicy (resourcemetrics.miloapis.com) these
// tests read.
type metricsPolicy struct {
	Spec struct {
		Generators []struct {
			Resource struct {
				Group    string `json:"group"`
				Resource string `json:"resource"`
			} `json:"resource"`
			Families []struct {
				Name    string         `json:"name"`
				Metrics []metricSeries `json:"metrics"`
			} `json:"families"`
		} `json:"generators"`
	} `json:"spec"`
}

type metricSeries struct {
	ForEach string `json:"forEach"`
	Value   string `json:"value"`
	Labels  []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"labels"`
}

type series struct {
	value  float64
	labels map[string]string
}

// TestWorkloadIdentityIssuerLastFetch checks the time an issuer's keys were
// last fetched. It is read from the issuer, so an alert on its age still
// fires while the controller that fetches is down. Pasted keys, and issuers
// not yet reconciled, report 0 rather than a time no fetch made.
func TestWorkloadIdentityIssuerLastFetch(t *testing.T) {
	metric := issuerMetric(t, "milo_workload_identity_issuers_last_fetch_timestamp")
	fetched := "2026-12-23T10:00:00Z"
	at, err := time.Parse(time.RFC3339, fetched)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		status map[string]any
		want   float64
	}{
		"not reconciled":             {nil, 0},
		"pasted keys":                {map[string]any{"lastFetchTime": fetched}, 0},
		"pasted keys, empty address": {map[string]any{"jwksUri": "", "lastFetchTime": fetched}, 0},
		"fetched, never succeeded":   {map[string]any{"jwksUri": "https://issuer.example.com/keys"}, 0},
		"fetched":                    {map[string]any{"jwksUri": "https://issuer.example.com/keys", "lastFetchTime": fetched}, float64(at.Unix())},
		"fetched keys gone stale": {map[string]any{
			"jwksUri": "https://issuer.example.com/keys", "lastFetchTime": fetched, "keySet": "",
		}, float64(at.Unix())},
	} {
		require.Equal(t, []series{{tc.want, map[string]string{"name": "i1"}}}, emit(t, metric, issuer(tc.status)), name)
	}
}

// TestWorkloadIdentityIssuerConditions checks one series per condition, and
// none for an issuer not yet reconciled.
func TestWorkloadIdentityIssuerConditions(t *testing.T) {
	metric := issuerMetric(t, "milo_workload_identity_issuers_status_condition")
	require.Empty(t, emit(t, metric, issuer(nil)))
	require.Empty(t, emit(t, metric, issuer(map[string]any{})))

	got := emit(t, metric, issuer(map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": "False", "reason": "KeySetStale"},
		map[string]any{"type": "Disabled", "status": "False", "reason": "Enabled"},
	}}))
	require.Equal(t, []series{
		{0, map[string]string{"name": "i1", "condition": "Ready", "reason": "KeySetStale", "status": "False"}},
		{0, map[string]string{"name": "i1", "condition": "Disabled", "reason": "Enabled", "status": "False"}},
	}, got)
}

func issuer(status map[string]any) map[string]any {
	obj := map[string]any{"metadata": map[string]any{"name": "i1"}}
	if status != nil {
		obj["status"] = status
	}
	return obj
}

// issuerMetric returns the one metric in the WorkloadIdentityIssuer family named family.
func issuerMetric(t *testing.T, family string) metricSeries {
	t.Helper()
	data, err := os.ReadFile("policy.yaml")
	require.NoError(t, err)
	var p metricsPolicy
	require.NoError(t, yaml.Unmarshal(data, &p))
	var found []metricSeries
	for _, g := range p.Spec.Generators {
		if g.Resource.Group != "iam.miloapis.com" || g.Resource.Resource != "workloadidentityissuers" {
			continue
		}
		for _, f := range g.Families {
			if f.Name == family {
				found = append(found, f.Metrics...)
			}
		}
	}
	require.Len(t, found, 1, "metrics in family %s", family)
	return found[0]
}

// emit evaluates metric against obj and returns the series it emits, the way
// resource-metrics does: "object" and "item" are dyn, with the strings,
// encoders, math, and lists extensions, and a metric with forEach is emitted
// once per list element. An evaluation error fails the test: resource-metrics
// drops the series, which hides an issuer as surely as emitting nothing.
func emit(t *testing.T, metric metricSeries, obj map[string]any) []series {
	t.Helper()
	env, err := cel.NewEnv(
		cel.Variable("object", cel.DynType),
		cel.Variable("item", cel.DynType),
		ext.Strings(), ext.Encoders(), ext.Math(), ext.Lists(),
	)
	require.NoError(t, err)
	eval := func(expr string, item any) ref.Val {
		t.Helper()
		ast, iss := env.Compile(expr)
		require.NoError(t, iss.Err(), "compiling %q", expr)
		prg, err := env.Program(ast)
		require.NoError(t, err)
		out, _, err := prg.Eval(map[string]any{"object": obj, "item": item})
		require.NoError(t, err, "evaluating %q", expr)
		return out
	}

	items := []any{nil}
	if metric.ForEach != "" {
		lister, ok := eval(metric.ForEach, nil).(traits.Lister)
		require.True(t, ok, "forEach must evaluate to a list")
		items = nil
		for it := lister.Iterator(); it.HasNext() == types.True; {
			items = append(items, it.Next())
		}
	}

	var out []series
	for _, item := range items {
		s := series{value: 1, labels: map[string]string{}}
		if metric.Value != "" {
			v, ok := eval(metric.Value, item).Value().(float64)
			require.True(t, ok, "value must be a double")
			s.value = v
		}
		for _, l := range metric.Labels {
			v, ok := eval(l.Value, item).Value().(string)
			require.True(t, ok, "label %s must be a string", l.Name)
			s.labels[l.Name] = v
		}
		out = append(out, s)
	}
	return out
}
