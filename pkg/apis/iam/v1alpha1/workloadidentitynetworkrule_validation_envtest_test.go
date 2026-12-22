package v1alpha1_test

import (
	"context"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
)

// The API validates the shape of claim conditions. The controller reports whether gateways can enforce them.

func networkRule(name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": iamv1alpha1.SchemeGroupVersion.String(),
		"kind":       "WorkloadIdentityNetworkRule",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}}
}

func networkRuleSpec(claims ...map[string]any) map[string]any {
	list := make([]any, len(claims))
	for i, c := range claims {
		list[i] = c
	}
	return map[string]any{
		"issuerRef":  map[string]any{"name": "sandboxes"},
		"networkRef": map[string]any{"namespace": "default", "name": "cust-0042"},
		"subject":    map[string]any{"claims": list},
	}
}

func TestAcceptedNetworkRules(t *testing.T) {
	cases := []struct {
		name string
		spec map[string]any
	}{
		{"one exact top-level claim", networkRuleSpec(in("/tenant_id", "cust-0042"))},
		{"a nested claim, which waits for the gateways", networkRuleSpec(in("/kubernetes.io/namespace", "payments"))},
		{"several values and Exists, which wait for the gateways", networkRuleSpec(in("/org", "a", "b"), exists("/sub"))},
		{"16 conditions", networkRuleSpec(repeat(in("/a", "x"), 16)...)},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := networkRule(fmt.Sprintf("accept-net-%d", i), tc.spec)
			if err := testClient(t).Create(context.Background(), obj); err != nil {
				t.Fatalf("refused: %v", err)
			}
			_ = testClient(t).Delete(context.Background(), obj)
		})
	}
}

func TestNetworkRuleDefaultsItsNetworkKind(t *testing.T) {
	c := testClient(t)
	obj := networkRule("defaulted-kind", networkRuleSpec(in("/tenant_id", "cust-0042")))
	if err := c.Create(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
	got := &iamv1alpha1.WorkloadIdentityNetworkRule{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "defaulted-kind"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.NetworkRef.APIGroup != "networking.datumapis.com" || got.Spec.NetworkRef.Kind != "Network" {
		t.Fatalf("networkRef = %+v, want the defaulted group networking.datumapis.com and kind Network", got.Spec.NetworkRef)
	}
}

func TestRefusedNetworkRules(t *testing.T) {
	const reserved = "iss, aud, exp, nbf, iat and jti are checked by other fields and cannot be named here"
	withNetwork := func(ref map[string]any) map[string]any {
		spec := networkRuleSpec(in("/tenant_id", "cust-0042"))
		spec["networkRef"] = ref
		return spec
	}
	noNetwork := networkRuleSpec(in("/tenant_id", "cust-0042"))
	delete(noNetwork, "networkRef")
	noIssuer := networkRuleSpec(in("/tenant_id", "cust-0042"))
	delete(noIssuer, "issuerRef")

	cases := []struct {
		name string
		spec map[string]any
		want string
	}{
		{"no conditions", networkRuleSpec(), "spec.subject.claims"},
		{"17 conditions", networkRuleSpec(repeat(in("/a", "x"), 17)...), "Too many"},
		{"iss", networkRuleSpec(in("/iss", "x")), reserved},
		{"aud", networkRuleSpec(in("/aud", "x")), reserved},
		{"exp", networkRuleSpec(exists("/exp")), reserved},
		{"nbf", networkRuleSpec(exists("/nbf")), reserved},
		{"iat", networkRuleSpec(exists("/iat")), reserved},
		{"jti", networkRuleSpec(in("/jti", "x")), reserved},
		{"no issuer reference", noIssuer, "spec.issuerRef: Required value"},
		{"no network reference", noNetwork, "spec.networkRef: Required value"},
		{"a network without a namespace", withNetwork(map[string]any{"name": "cust-0042"}), "spec.networkRef.namespace: Required value"},
		{"a network without a name", withNetwork(map[string]any{"namespace": "default"}), "spec.networkRef.name: Required value"},
		{"another API group", withNetwork(map[string]any{"apiGroup": "connect.datumapis.com", "namespace": "default", "name": "x"}), "Unsupported value"},
		{"another kind", withNetwork(map[string]any{"kind": "ConnectGateway", "namespace": "default", "name": "x"}), "Unsupported value"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := networkRule(fmt.Sprintf("refuse-net-%d", i), tc.spec)
			err := testClient(t).Create(context.Background(), obj)
			if err == nil {
				_ = testClient(t).Delete(context.Background(), obj)
			}
			expectInvalid(t, err, tc.want)
		})
	}
}

func TestNetworkRuleReferencesAreFixed(t *testing.T) {
	c := testClient(t)
	obj := networkRule("fixed-refs", networkRuleSpec(in("/tenant_id", "cust-0042")))
	if err := c.Create(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })

	got := &iamv1alpha1.WorkloadIdentityNetworkRule{}
	for _, tc := range []struct {
		change func(r *iamv1alpha1.WorkloadIdentityNetworkRule)
		want   string
	}{
		{func(r *iamv1alpha1.WorkloadIdentityNetworkRule) { r.Spec.IssuerRef.Name = "other" }, "issuerRef cannot be changed"},
		{func(r *iamv1alpha1.WorkloadIdentityNetworkRule) { r.Spec.NetworkRef.Name = "other" }, "networkRef cannot be changed"},
		{func(r *iamv1alpha1.WorkloadIdentityNetworkRule) { r.Spec.NetworkRef.Namespace = "team-b" }, "networkRef cannot be changed"},
	} {
		if err := c.Get(context.Background(), client.ObjectKey{Name: "fixed-refs"}, got); err != nil {
			t.Fatal(err)
		}
		tc.change(got)
		expectInvalid(t, c.Update(context.Background(), got), tc.want)
	}

	// The conditions and disabled may change.
	if err := c.Get(context.Background(), client.ObjectKey{Name: "fixed-refs"}, got); err != nil {
		t.Fatal(err)
	}
	got.Spec.Disabled = true
	got.Spec.Subject.Claims = []iamv1alpha1.ClaimCondition{{Path: "/tenant_id", Operator: iamv1alpha1.ClaimOperatorIn, Values: []string{"cust-0043"}}}
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatalf("changing the conditions and disabled was refused: %v", err)
	}
}
