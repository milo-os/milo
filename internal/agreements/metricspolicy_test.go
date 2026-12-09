package agreements

import (
	"os"
	"path/filepath"
	"testing"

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
			Name     string `json:"name"`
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

// series is one emitted sample.
type series struct {
	value  float64
	labels map[string]string
}

// TestTermsAcceptedMetrics checks the TermsAccepted series that the iam and
// resourcemanager metrics policies emit for users and organizations. A
// subject without the condition, which is every subject while the
// Agreements feature gate is off, must emit no series, so a query for
// status False or value 0 doesn't count it as owing a document.
//
// It evaluates the shipped CEL the way resource-metrics does (see
// internal/policy/cel.go and internal/metrics/builder.go in
// milo-os/resource-metrics): "object" and "item" are dyn, with the strings,
// encoders, math, and lists extensions, and a metric with forEach is emitted
// once per list element.
func TestTermsAcceptedMetrics(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, tc := range []struct {
		file, group, resource, family string
	}{
		{"config/services/iam/telemetry/metrics/policy.yaml", "iam.miloapis.com", "users", "milo_users_status_condition"},
		{"config/services/resourcemanager/telemetry/metrics/policy.yaml", "resourcemanager.miloapis.com", "organizations", "milo_organizations_status_condition"},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			metric := termsAcceptedMetric(t, filepath.Join(root, tc.file), tc.group, tc.resource, tc.family)

			condition := func(typ, status, reason string) map[string]any {
				return map[string]any{"type": typ, "status": status, "reason": reason}
			}
			subject := func(status map[string]any) map[string]any {
				obj := map[string]any{"metadata": map[string]any{"name": "s1"}}
				if status != nil {
					obj["status"] = status
				}
				return obj
			}

			for name, obj := range map[string]map[string]any{
				"no status":                subject(nil),
				"no conditions":            subject(map[string]any{}),
				"other conditions only":    subject(map[string]any{"conditions": []any{condition("Ready", "True", "Reconciled")}}),
				"empty list of conditions": subject(map[string]any{"conditions": []any{}}),
			} {
				require.Empty(t, emit(t, metric, obj), "%s: a subject without TermsAccepted emitted a series", name)
			}

			got := emit(t, metric, subject(map[string]any{"conditions": []any{
				condition("Ready", "True", "Reconciled"),
				condition("TermsAccepted", "False", "AcceptancePending"),
			}}))
			require.Equal(t, []series{{0, map[string]string{
				"name": "s1", "namespace": "", "condition": "TermsAccepted", "reason": "AcceptancePending", "status": "False",
			}}}, got)

			got = emit(t, metric, subject(map[string]any{"conditions": []any{
				condition("TermsAccepted", "True", "AllAccepted"),
			}}))
			require.Equal(t, []series{{1, map[string]string{
				"name": "s1", "namespace": "", "condition": "TermsAccepted", "reason": "AllAccepted", "status": "True",
			}}}, got)
		})
	}
}

// termsAcceptedMetric returns the metric in family whose condition label is
// TermsAccepted.
func termsAcceptedMetric(t *testing.T, file, group, resource, family string) metricSeries {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var p metricsPolicy
	require.NoError(t, yaml.Unmarshal(data, &p))
	for _, g := range p.Spec.Generators {
		if g.Resource.Group != group || g.Resource.Resource != resource {
			continue
		}
		for _, f := range g.Families {
			if f.Name != family {
				continue
			}
			for _, m := range f.Metrics {
				for _, l := range m.Labels {
					if l.Name == "condition" && l.Value == "'TermsAccepted'" {
						return m
					}
				}
			}
		}
	}
	t.Fatalf("%s: no TermsAccepted metric in family %s for %s/%s", file, family, group, resource)
	return metricSeries{}
}

// emit evaluates metric against obj and returns the series it emits. An
// evaluation error fails the test: resource-metrics drops the series and
// counts an error, which hides a subject as surely as emitting nothing.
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
