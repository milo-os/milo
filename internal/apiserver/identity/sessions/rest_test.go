package sessions

import (
	"context"
	"testing"

	identityapi "go.miloapis.com/milo/pkg/apis/identity"
	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"

	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	authuser "k8s.io/apiserver/pkg/authentication/user"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
)

type recordingBackend struct {
	listOpts *metav1.ListOptions
}

func (b *recordingBackend) ListSessions(_ context.Context, _ authuser.Info, opts *metav1.ListOptions) (*identityv1alpha1.SessionList, error) {
	b.listOpts = opts
	return &identityv1alpha1.SessionList{}, nil
}

func (b *recordingBackend) GetSession(context.Context, authuser.Info, string) (*identityv1alpha1.Session, error) {
	return &identityv1alpha1.Session{}, nil
}

func (b *recordingBackend) DeleteSession(context.Context, authuser.Info, string) error { return nil }

// convertedSelector parses raw the way the apiserver does for a list request:
// parse, then run every term through the scheme's Session field label
// conversion. Terms the conversion drops collapse the selector to Everything.
func convertedSelector(t *testing.T, raw string) fields.Selector {
	t.Helper()
	scheme := runtime.NewScheme()
	identityapi.Install(scheme)
	gvk := identityv1alpha1.SchemeGroupVersion.WithKind("Session")

	sel, err := fields.ParseSelector(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	sel, err = sel.Transform(func(label, value string) (string, string, error) {
		return scheme.ConvertFieldLabel(gvk, label, value)
	})
	if err != nil {
		t.Fatalf("convert %q: %v", raw, err)
	}
	return sel
}

func TestList_ForwardsStatusActiveSelector(t *testing.T) {
	tests := []struct {
		name     string
		selector string
		want     fields.Set
	}{
		{name: "status.active alone", selector: "status.active=true", want: fields.Set{"status.active": "true"}},
		{
			name:     "status.active with status.userUID",
			selector: "status.userUID=user-123,status.active=true",
			want:     fields.Set{"status.userUID": "user-123", "status.active": "true"},
		},
		{name: "status.recent alone", selector: "status.recent=true", want: fields.Set{"status.recent": "true"}},
		{
			name:     "status.recent with status.userUID",
			selector: "status.userUID=user-123,status.recent=true",
			want:     fields.Set{"status.userUID": "user-123", "status.recent": "true"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &recordingBackend{}
			ctx := apirequest.WithUser(context.Background(), &authuser.DefaultInfo{Name: "alice", UID: "user-123"})

			_, err := NewREST(backend).List(ctx, &metainternalversion.ListOptions{
				FieldSelector: convertedSelector(t, tt.selector),
			})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if backend.listOpts == nil {
				t.Fatal("backend did not receive list options")
			}

			got, err := fields.ParseSelector(backend.listOpts.FieldSelector)
			if err != nil {
				t.Fatalf("backend got unparsable selector %q: %v", backend.listOpts.FieldSelector, err)
			}
			if n := len(got.Requirements()); n != len(tt.want) {
				t.Fatalf("backend field selector = %q, want %d terms %v", got.String(), len(tt.want), tt.want)
			}
			for label, value := range tt.want {
				if v, ok := got.RequiresExactMatch(label); !ok || v != value {
					t.Fatalf("backend field selector = %q, missing %s=%s", got.String(), label, value)
				}
			}
		})
	}
}
