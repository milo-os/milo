package v1alpha1_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// The condition schema's edges are tested once, here, through the network rule. The API validates the shape of claim
// conditions. The controller reports whether gateways can enforce them.

func in(path string, values ...string) map[string]any {
	list := make([]any, len(values))
	for i, v := range values {
		list[i] = v
	}
	return map[string]any{"path": path, "operator": "In", "values": list}
}

func exists(path string) map[string]any {
	return map[string]any{"path": path, "operator": "Exists"}
}

func repeat(c map[string]any, n int) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		out[i] = c
	}
	return out
}

func TestAcceptedConditions(t *testing.T) {
	thirtyTwo := make([]string, 32)
	for i := range thirtyTwo {
		thirtyTwo[i] = fmt.Sprint(i)
	}
	cases := []struct {
		name      string
		condition map[string]any
	}{
		{"escaped names", in("/a~1b~0c", "x")},
		{"the empty name", in("/", "x")},
		{"a verifier's claim name below the top", in("/ctx/iss", "x")},
		{"Exists", exists("/environment")},
		{"Exists with an empty values list", map[string]any{"path": "/environment", "operator": "Exists", "values": []any{}}},
		{"32 values", in("/team", thirtyTwo...)},
		{"a value of 256 characters in more bytes", in("/team", strings.Repeat("é", 256))},
		{"a path of 256 characters", exists("/" + strings.Repeat("p", 255))},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := networkRule(fmt.Sprintf("accept-cond-%d", i), networkRuleSpec(tc.condition))
			if err := testClient(t).Create(context.Background(), obj); err != nil {
				t.Fatalf("refused: %v", err)
			}
			_ = testClient(t).Delete(context.Background(), obj)
		})
	}
}

func TestRefusedConditions(t *testing.T) {
	const (
		reserved = "iss, aud, exp, nbf, iat and jti are checked by other fields and cannot be named here"
		values   = "In needs 1 to 32 values, and Exists takes none"
		pattern  = "should match"
	)
	thirtyThree := make([]string, 33)
	for i := range thirtyThree {
		thirtyThree[i] = fmt.Sprint(i)
	}
	cases := []struct {
		name      string
		condition map[string]any
		want      string
	}{
		{"In without values", map[string]any{"path": "/a", "operator": "In"}, values},
		{"In with an empty values list", map[string]any{"path": "/a", "operator": "In", "values": []any{}}, values},
		{"33 values", in("/a", thirtyThree...), "Too many"},
		{"a value over 256 characters", in("/a", strings.Repeat("x", 257)), "Too long"},
		{"a value over 256 characters in more bytes", in("/a", strings.Repeat("é", 257)), "Too long"},
		{"Exists with values", map[string]any{"path": "/a", "operator": "Exists", "values": []any{"x"}}, values},
		{"an unknown operator", map[string]any{"path": "/a", "operator": "Equals", "values": []any{"x"}}, "Unsupported value"},
		{"an operator in lower case", map[string]any{"path": "/a", "operator": "in", "values": []any{"x"}}, "Unsupported value"},
		{"a path that isn't a pointer", exists("repository_id"), pattern},
		{"an empty path", exists(""), "spec.subject.claims[0].path"},
		{"a bad escape", exists("/a~2b"), pattern},
		{"a trailing tilde", exists("/a~"), pattern},
		{"a path over 256 characters", exists("/" + strings.Repeat("p", 256)), "Too long"},
		{"an element of aud", in("/aud/0", "x"), reserved},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := networkRule(fmt.Sprintf("refuse-cond-%d", i), networkRuleSpec(tc.condition))
			err := testClient(t).Create(context.Background(), obj)
			if err == nil {
				_ = testClient(t).Delete(context.Background(), obj)
			}
			expectInvalid(t, err, tc.want)
		})
	}
}
