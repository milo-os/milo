package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	identityapi "go.miloapis.com/milo/pkg/apis/identity"
	identityv1alpha1 "go.miloapis.com/milo/pkg/apis/identity/v1alpha1"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	authuser "k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/handlers"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
)

// serveList sends a sessions list request with the given field selector
// through the apiserver's ListResource handler, which runs every selector
// term through the scheme's field label conversion before calling List.
func serveList(t *testing.T, backend *recordingBackend, fieldSelector string) *httptest.ResponseRecorder {
	t.Helper()

	scheme := runtime.NewScheme()
	identityapi.Install(scheme)
	metav1.AddToGroupVersion(scheme, schema.GroupVersion{Version: "v1"})
	codecs := serializer.NewCodecFactory(scheme)

	gv := identityv1alpha1.SchemeGroupVersion
	scope := &handlers.RequestScope{
		Namer:            handlers.ContextBasedNaming{Namer: meta.NewAccessor(), ClusterScoped: true},
		Serializer:       codecs,
		ParameterCodec:   runtime.NewParameterCodec(scheme),
		Creater:          scheme,
		Convertor:        scheme,
		Defaulter:        scheme,
		Typer:            scheme,
		UnsafeConvertor:  scheme,
		Resource:         gv.WithResource("sessions"),
		Kind:             gv.WithKind("Session"),
		MetaGroupVersion: metav1.SchemeGroupVersion,
		HubGroupVersion:  gv,
	}

	storage := NewREST(backend)
	handler := handlers.ListResource(storage, nil, scope, false, time.Minute)

	target := "/apis/identity.miloapis.com/v1alpha1/sessions?fieldSelector=" + url.QueryEscape(fieldSelector)
	req := httptest.NewRequest(http.MethodGet, target, nil)
	ctx := apirequest.WithUser(context.Background(), &authuser.DefaultInfo{Name: "alice", UID: "user-123"})
	ctx = apirequest.WithRequestInfo(ctx, &apirequest.RequestInfo{
		IsResourceRequest: true,
		Verb:              "list",
		APIGroup:          gv.Group,
		APIVersion:        gv.Version,
		Resource:          "sessions",
	})
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestListHandler_FieldSelectors(t *testing.T) {
	tests := []struct {
		name         string
		selector     string
		wantStatus   int
		wantInBody   string
		wantBackend  bool
		wantSelector string
	}{
		{
			name:         "supported labels reach the backend",
			selector:     "status.userUID=user-123,status.active=true",
			wantStatus:   http.StatusOK,
			wantBackend:  true,
			wantSelector: "status.active=true,status.userUID=user-123",
		},
		{
			name:         "status.recent reaches the backend",
			selector:     "status.userUID=user-123,status.recent=true",
			wantStatus:   http.StatusOK,
			wantBackend:  true,
			wantSelector: "status.recent=true,status.userUID=user-123",
		},
		{
			name:       "unsupported label is a bad request naming the label",
			selector:   "status.userUID=user-123,status.provider=zitadel",
			wantStatus: http.StatusBadRequest,
			wantInBody: "field label not supported: status.provider",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &recordingBackend{}
			rec := serveList(t, backend, tt.selector)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if tt.wantInBody != "" && !strings.Contains(rec.Body.String(), tt.wantInBody) {
				t.Fatalf("body %q does not contain %q", rec.Body.String(), tt.wantInBody)
			}
			if got := backend.listOpts != nil; got != tt.wantBackend {
				t.Fatalf("backend called = %v, want %v", got, tt.wantBackend)
			}
			if tt.wantBackend && backend.listOpts.FieldSelector != tt.wantSelector {
				t.Fatalf("backend field selector = %q, want %q", backend.listOpts.FieldSelector, tt.wantSelector)
			}
		})
	}
}
