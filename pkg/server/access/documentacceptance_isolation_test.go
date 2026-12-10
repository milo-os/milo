package access_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiextensionsinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/request/bearertoken"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapifilters "k8s.io/apiserver/pkg/endpoints/filters"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"go.miloapis.com/milo/internal/apiserver/admission/plugin/accessowner"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	"go.miloapis.com/milo/pkg/server/access"
	"go.miloapis.com/milo/pkg/server/filters"
)

var acceptances = schema.GroupVersionResource{Group: "agreements.miloapis.com", Version: "v1alpha1", Resource: "documentacceptances"}

// TestDocumentAcceptanceIsolation runs list, get, watch, and create on
// DocumentAcceptances as one ordinary user, alice, against bob's, in every
// context Milo serves outside projects. Every iam-user-self-manage role
// binding grants documentacceptances create, get, and list, so this checks
// that grant reaches only the user's own acceptances.
//
// What is real here:
//   - an API server (envtest) serving the shipped DocumentAcceptance CRD, so
//     the owner field selector runs in real storage;
//   - Milo's user and organization context handlers and authorization
//     decorators, the stock authentication and authorization filters, the
//     access filter, and the AccessRuleOwnerEnforcement admission plugin, in
//     the order cmd/milo/apiserver builds them;
//   - the shipped roles (config/roles/iam-user-self-manage.yaml and
//     config/services/agreements/iam/roles), the shipped ProtectedResource,
//     the shipped read bindings, and the user-self-manage-<user> binding the
//     User webhook creates.
//
// What is a model: Milo's authorizer is openfga-provider, which runs outside
// this repository. miloAuthorizer reproduces the objects its
// SubjectAccessReviewAuthorizer checks (internal/webhook/
// subjectaccessreview_authorizer.go in milo-os/openfga-provider): the
// resource's kind-level Root, then for a collection request the parent named
// by the request's context, or for a named request the instance, and in a
// user or organization context also the scope's Root and the scope's
// instance. A binding on a resource grants its role there and on the
// resource's descendants. The model is generous to alice: every acceptance
// counts as a descendant of its accepter and of its organization subject. If
// openfga-provider ever authorizes a platform-context request through a
// binding on a User, this test can't see it.
func TestDocumentAcceptanceIsolation(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("KUBEBUILDER_ASSETS must be set in CI; this test needs an envtest API server")
		}
		t.Skip("KUBEBUILDER_ASSETS is not set; run setup-envtest to provide an envtest API server")
	}
	root := filepath.Join("..", "..", "..")
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(root, "config", "crd", "bases", "agreements")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = testEnv.Stop() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	admin, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	for _, a := range []*unstructured.Unstructured{
		acceptance("alice-tos", "iam.miloapis.com", "User", "alice", "alice"),
		acceptance("bob-tos", "iam.miloapis.com", "User", "bob", "bob"),
		acceptance("acme-tos-by-bob", "resourcemanager.miloapis.com", "Organization", "acme", "bob"),
	} {
		_, err := admin.Resource(acceptances).Create(ctx, a, metav1.CreateOptions{})
		require.NoError(t, err)
	}

	authz := newMiloAuthorizer(t, root)
	// The binding the User webhook creates for every user.
	for _, u := range []string{"alice", "bob"} {
		authz.bindRole(t, "iam-user-self-manage", "User:"+u, "iam.miloapis.com/User:"+u, "")
	}
	srv := newMiloServer(t, ctx, cfg, authorizer.AuthorizerFunc(authz.Authorize))

	const (
		userCtx     = "/apis/iam.miloapis.com/v1alpha1/users/%s/control-plane"
		orgCtx      = "/apis/resourcemanager.miloapis.com/v1alpha1/organizations/%s/control-plane"
		platformCtx = ""
	)
	as := func(token, prefix string) dynamic.ResourceInterface {
		c, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL + prefix, BearerToken: token})
		require.NoError(t, err)
		return c.Resource(acceptances)
	}
	names := func(t *testing.T, c dynamic.ResourceInterface, opts metav1.ListOptions) []string {
		t.Helper()
		list, err := c.List(ctx, opts)
		require.NoError(t, err)
		var out []string
		for _, i := range list.Items {
			out = append(out, i.GetName())
		}
		slices.Sort(out)
		return out
	}
	requireStatus := func(t *testing.T, err error, code int32, what string) {
		t.Helper()
		require.Error(t, err, what)
		status, ok := err.(apierrors.APIStatus)
		require.True(t, ok, "%s: %v", what, err)
		require.Equal(t, code, status.Status().Code, "%s: %v", what, err)
	}

	t.Run("alice in her own user context sees only her acceptances", func(t *testing.T) {
		c := as("alice", fmt.Sprintf(userCtx, "alice"))
		require.Equal(t, []string{"alice-tos"}, names(t, c, metav1.ListOptions{}))
		// The filter replaces the client's terms on the owner field with its
		// own, so asking for bob's returns alice's.
		require.Equal(t, []string{"alice-tos"}, names(t, c, metav1.ListOptions{FieldSelector: "spec.accepterRef.name=bob"}), "a field selector widened the list")
		require.Equal(t, []string{"alice-tos"}, names(t, c, metav1.ListOptions{FieldSelector: "spec.accepterRef.name!=alice"}), "a field selector widened the list")

		_, err := c.Get(ctx, "alice-tos", metav1.GetOptions{})
		require.NoError(t, err)
		_, err = c.Get(ctx, "bob-tos", metav1.GetOptions{})
		requireStatus(t, err, http.StatusNotFound, "get bob's acceptance")
		_, err = c.Get(ctx, "acme-tos-by-bob", metav1.GetOptions{})
		requireStatus(t, err, http.StatusNotFound, "get bob's acceptance for acme")

		_, err = c.Create(ctx, acceptance("forged-for-bob", "iam.miloapis.com", "User", "bob", "bob"), metav1.CreateOptions{})
		requireStatus(t, err, http.StatusForbidden, "create an acceptance with bob as the accepter")
		_, err = c.Create(ctx, acceptance("alice-for-acme", "resourcemanager.miloapis.com", "Organization", "acme", "bob"), metav1.CreateOptions{})
		requireStatus(t, err, http.StatusForbidden, "create an acceptance for acme with bob as the accepter")
		_, err = c.Create(ctx, acceptance("alice-privacy", "iam.miloapis.com", "User", "alice", "alice"), metav1.CreateOptions{})
		require.NoError(t, err, "create her own acceptance")

		_, err = c.Watch(ctx, metav1.ListOptions{})
		requireStatus(t, err, http.StatusForbidden, "watch: iam-user-self-manage doesn't grant it")
	})

	t.Run("alice in bob's user context is refused", func(t *testing.T) {
		c := as("alice", fmt.Sprintf(userCtx, "bob"))
		_, err := c.List(ctx, metav1.ListOptions{})
		requireStatus(t, err, http.StatusForbidden, "list")
		_, err = c.Get(ctx, "bob-tos", metav1.GetOptions{})
		requireStatus(t, err, http.StatusForbidden, "get")
		_, err = c.Create(ctx, acceptance("forged-in-bobs-context", "iam.miloapis.com", "User", "bob", "bob"), metav1.CreateOptions{})
		requireStatus(t, err, http.StatusForbidden, "create")
	})

	t.Run("alice in the platform context is refused", func(t *testing.T) {
		c := as("alice", platformCtx)
		_, err := c.List(ctx, metav1.ListOptions{})
		requireStatus(t, err, http.StatusForbidden, "list")
		_, err = c.Watch(ctx, metav1.ListOptions{})
		requireStatus(t, err, http.StatusForbidden, "watch")
		_, err = c.Get(ctx, "bob-tos", metav1.GetOptions{})
		requireStatus(t, err, http.StatusForbidden, "get bob's acceptance")
		_, err = c.Create(ctx, acceptance("forged-in-platform", "iam.miloapis.com", "User", "bob", "bob"), metav1.CreateOptions{})
		requireStatus(t, err, http.StatusForbidden, "create")
	})

	t.Run("alice in an organization context is refused without an organization role", func(t *testing.T) {
		c := as("alice", fmt.Sprintf(orgCtx, "acme"))
		_, err := c.List(ctx, metav1.ListOptions{})
		requireStatus(t, err, http.StatusForbidden, "list")
		_, err = c.Get(ctx, "acme-tos-by-bob", metav1.GetOptions{})
		requireStatus(t, err, http.StatusForbidden, "get")
	})

	t.Run("an organization role that grants acceptances still shows alice only hers", func(t *testing.T) {
		// No shipped organization role grants acceptances. Bind the widest
		// shipped role that does to alice on acme, so the organization
		// context's owner rule is what's tested.
		authz.bindRole(t, "agreements.miloapis.com-acceptance-recorder", "User:alice", "resourcemanager.miloapis.com/Organization:acme", "")
		t.Cleanup(func() { authz.unbind("resourcemanager.miloapis.com/Organization:acme") })

		c := as("alice", fmt.Sprintf(orgCtx, "acme"))
		require.Equal(t, []string{"alice-privacy", "alice-tos"}, names(t, c, metav1.ListOptions{}))
		_, err := c.Get(ctx, "acme-tos-by-bob", metav1.GetOptions{})
		requireStatus(t, err, http.StatusNotFound, "get bob's acceptance for acme")
		_, err = c.Create(ctx, acceptance("forged-for-acme", "resourcemanager.miloapis.com", "Organization", "acme", "bob"), metav1.CreateOptions{})
		requireStatus(t, err, http.StatusForbidden, "create an acceptance for acme with bob as the accepter")
	})

	t.Run("a platform service bound to acceptance-recorder sees every acceptance", func(t *testing.T) {
		// The control: the platform context has no owner rule, so a caller
		// the authorizer admits there sees everything. That is why the
		// refusals above rest on the authorizer.
		authz.bindRole(t, "agreements.miloapis.com-acceptance-recorder", "User:crm", "", "agreements.miloapis.com/DocumentAcceptance")
		c := as("crm", platformCtx)
		require.Equal(t, []string{"acme-tos-by-bob", "alice-privacy", "alice-tos", "bob-tos"}, names(t, c, metav1.ListOptions{}))
	})
}

// acceptance builds an acceptance the CRD admits, with the fields the
// agreements webhooks would fill in. Those webhooks don't run here; the
// access filter and owner plugin don't depend on them.
func acceptance(name, subjectGroup, subjectKind, subject, accepter string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": acceptances.GroupVersion().String(),
		"kind":       "DocumentAcceptance",
		"metadata":   map[string]any{"name": name},
		"spec": map[string]any{
			"documentRevisionRef": map[string]any{
				"name": "terms-of-service-v1-0-0", "version": "v1.0.0",
				"contentHash": "sha256:7138c2af84abe17f68978419578b73398a10eeb74123fe80c906be2ce60881f4",
			},
			"acceptedAt":  "2026-12-02T09:30:00Z",
			"subjectRef":  map[string]any{"apiGroup": subjectGroup, "kind": subjectKind, "name": subject},
			"accepterRef": map[string]any{"apiGroup": "iam.miloapis.com", "kind": "User", "name": accepter},
			"context":     map[string]any{"method": "Web"},
			"signature":   map[string]any{"type": "Checkbox"},
		},
	}}
}

// newMiloServer serves Milo's filters for requests outside projects in front
// of the envtest API server.
func newMiloServer(t *testing.T, ctx context.Context, cfg *rest.Config, authz authorizer.Authorizer) *httptest.Server {
	t.Helper()
	crds, err := apiextensionsclient.NewForConfig(cfg)
	require.NoError(t, err)
	factory := apiextensionsinformers.NewSharedInformerFactory(crds, 0)
	rules := access.NewRules()
	require.NoError(t, rules.Attach(factory))
	factory.Start(ctx.Done())
	require.Eventually(t, rules.HasSynced, 30*time.Second, 50*time.Millisecond)
	require.Equal(t, access.Enforced, rules.Lookup(acceptances.GroupResource()).State, "the shipped CRD's owner rule isn't enforced")

	loopback, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	owner := accessowner.NewPlugin()
	owner.SetAccessRules(rules)
	require.NoError(t, owner.ValidateInitialization())

	upstream, err := url.Parse(cfg.Host)
	require.NoError(t, err)
	transport, err := rest.TransportFor(cfg)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstream)
			r.Out.Header.Del("Authorization")
		},
		Transport: transport,
	}

	codecs := scheme.Codecs
	var handler http.Handler = proxy
	handler = admit(handler, owner)
	handler = (&access.Filter{Rules: rules, Authorizer: authz, Client: loopback, Serializer: codecs}).Wrap(handler)
	handler = genericapifilters.WithAuthorization(handler, authz, codecs)
	handler = filters.UserContextAuthorizationDecorator(handler)
	handler = filters.OrganizationContextAuthorizationDecorator(handler)
	handler = genericapifilters.WithAuthentication(handler, bearertoken.New(authenticator.TokenFunc(
		func(_ context.Context, token string) (*authenticator.Response, bool, error) {
			// Milo users authenticate with their User name as UID.
			return &authenticator.Response{User: &user.DefaultInfo{
				Name: token + "@example.com", UID: token, Groups: []string{user.AllAuthenticated},
			}}, true, nil
		})), genericapifilters.Unauthorized(codecs), nil, nil)
	handler = genericapifilters.WithRequestInfo(handler, &request.RequestInfoFactory{
		APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api"),
	})
	handler = filters.OrganizationContextHandler(handler, codecs)
	handler = filters.UserContextHandler(handler, codecs)

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// admit runs the AccessRuleOwnerEnforcement plugin on creates, as the API
// server's admission chain would.
func admit(next http.Handler, plugin *accessowner.Plugin) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		info, _ := request.RequestInfoFrom(req.Context())
		if info == nil || info.Verb != "create" || info.Resource != acceptances.Resource {
			next.ServeHTTP(w, req)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			responsewriters.InternalError(w, req, err)
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON(body); err != nil {
			responsewriters.InternalError(w, req, err)
			return
		}
		u, _ := request.UserFrom(req.Context())
		attrs := admission.NewAttributesRecord(obj, nil, obj.GroupVersionKind(), "", obj.GetName(),
			acceptances, "", admission.Create, &metav1.CreateOptions{}, false, u)
		if err := plugin.Validate(req.Context(), attrs, nil); err != nil {
			status, ok := err.(apierrors.APIStatus)
			if !ok {
				status = apierrors.NewInternalError(err)
			}
			responsewriters.ErrorNegotiated(status.(error), scheme.Codecs, acceptances.GroupVersion(), w, req)
			return
		}
		next.ServeHTTP(w, req)
	})
}

// miloAuthorizer models openfga-provider's decision for the shipped roles.
// See TestDocumentAcceptanceIsolation for what it reproduces.
type miloAuthorizer struct {
	roles       map[string][]string // role name to its effective permissions
	permissions map[string][]string // "group/plural" to the verbs its ProtectedResource registers
	kinds       map[string]string   // "group/plural" to "service/Kind"
	bindings    []roleBinding
}

type roleBinding struct {
	subject     string // "User:<uid>" or "Group:<name>"
	permissions []string
	object      string // a resource instance, "group/Kind:name"; empty for a kind binding
	kind        string // "group/Kind" for a kind binding
}

func newMiloAuthorizer(t *testing.T, root string) *miloAuthorizer {
	t.Helper()
	a := &miloAuthorizer{roles: map[string][]string{}, permissions: map[string][]string{}, kinds: map[string]string{}}

	type role struct {
		Metadata struct{ Name string }
		Spec     struct {
			IncludedPermissions []string `json:"includedPermissions"`
			InheritedRoles      []struct{ Name string }
		}
	}
	raw := map[string]role{}
	readAll := func(dir string, fn func([]byte)) {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") || strings.HasPrefix(e.Name(), "kustom") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			require.NoError(t, err)
			fn(data)
		}
	}
	addRole := func(data []byte) {
		var r role
		require.NoError(t, yaml.Unmarshal(data, &r))
		raw[r.Metadata.Name] = r
	}
	data, err := os.ReadFile(filepath.Join(root, "config", "roles", "iam-user-self-manage.yaml"))
	require.NoError(t, err)
	addRole(data)
	readAll(filepath.Join(root, "config", "services", "agreements", "iam", "roles"), addRole)
	var flatten func(name string) []string
	flatten = func(name string) []string {
		r, ok := raw[name]
		require.True(t, ok, "role %s isn't shipped", name)
		perms := slices.Clone(r.Spec.IncludedPermissions)
		for _, in := range r.Spec.InheritedRoles {
			perms = append(perms, flatten(in.Name)...)
		}
		return perms
	}
	for name := range raw {
		a.roles[name] = flatten(name)
	}

	readAll(filepath.Join(root, "config", "services", "agreements", "iam", "protected-resources"), func(data []byte) {
		var pr iamv1alpha1.ProtectedResource
		require.NoError(t, yaml.Unmarshal(data, &pr))
		key := pr.Spec.ServiceRef.Name + "/" + pr.Spec.Plural
		a.permissions[key] = pr.Spec.Permissions
		a.kinds[key] = pr.Spec.ServiceRef.Name + "/" + pr.Spec.Kind
	})

	// The read bindings every signed-in user gets.
	readAll(filepath.Join(root, "config", "services", "agreements", "iam", "policies"), func(data []byte) {
		var pb iamv1alpha1.PolicyBinding
		require.NoError(t, yaml.Unmarshal(data, &pb))
		require.NotNil(t, pb.Spec.ResourceSelector.ResourceKind, "%s: only kind bindings are modelled", pb.Name)
		for _, s := range pb.Spec.Subjects {
			a.bindRole(t, pb.Spec.RoleRef.Name, s.Kind+":"+s.Name, "",
				pb.Spec.ResourceSelector.ResourceKind.APIGroup+"/"+pb.Spec.ResourceSelector.ResourceKind.Kind)
		}
	})
	return a
}

func (a *miloAuthorizer) bindRole(t *testing.T, role, subject, object, kind string) {
	t.Helper()
	perms, ok := a.roles[role]
	require.True(t, ok, "role %s isn't shipped", role)
	a.bindings = append(a.bindings, roleBinding{subject: subject, permissions: perms, object: object, kind: kind})
}

func (a *miloAuthorizer) unbind(object string) {
	a.bindings = slices.DeleteFunc(a.bindings, func(b roleBinding) bool { return b.object == object })
}

func (a *miloAuthorizer) Authorize(ctx context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
	if !attrs.IsResourceRequest() {
		return authorizer.DecisionNoOpinion, "", nil
	}
	key := attrs.GetAPIGroup() + "/" + attrs.GetResource()
	kind, ok := a.kinds[key]
	if !ok || !slices.Contains(a.permissions[key], attrs.GetVerb()) || attrs.GetSubresource() != "" {
		return authorizer.DecisionDeny, "permission not registered", nil
	}
	permission := key + "." + attrs.GetVerb()
	rootObject := "iam.miloapis.com/Root:" + kind

	extra := attrs.GetUser().GetExtra()
	var parent, parentKind string
	if g, k, n := extra[iamv1alpha1.ParentAPIGroupExtraKey], extra[iamv1alpha1.ParentKindExtraKey], extra[iamv1alpha1.ParentNameExtraKey]; len(g) == 1 && len(k) == 1 && len(n) == 1 {
		parent, parentKind = g[0]+"/"+k[0]+":"+n[0], g[0]+"/"+k[0]
	}

	var objects []string
	switch {
	case attrs.GetName() != "" && !slices.Contains([]string{"list", "create", "watch"}, attrs.GetVerb()):
		objects = append(objects, kind+":"+attrs.GetName())
	case parent != "":
		objects = append(objects, parent)
	default:
		objects = append(objects, rootObject)
	}
	objects = append(objects, rootObject)
	if parent != "" {
		objects = append(objects, "iam.miloapis.com/Root:"+parentKind, parent)
	}

	subjects := []string{"User:" + attrs.GetUser().GetUID()}
	for _, g := range attrs.GetUser().GetGroups() {
		subjects = append(subjects, "Group:"+g)
	}
	for _, b := range a.bindings {
		if !slices.Contains(subjects, b.subject) || !slices.Contains(b.permissions, permission) {
			continue
		}
		for _, o := range objects {
			if a.grants(ctx, b, o) {
				return authorizer.DecisionAllow, "", nil
			}
		}
	}
	return authorizer.DecisionDeny, "", nil
}

// grants reports whether b's role holds on object: the binding's own
// resource, its descendants, or for a kind binding, the kind's Root.
func (a *miloAuthorizer) grants(ctx context.Context, b roleBinding, object string) bool {
	if b.kind != "" {
		return object == "iam.miloapis.com/Root:"+b.kind
	}
	if object == b.object {
		return true
	}
	return slices.Contains(ancestors(ctx, object), b.object)
}

// ancestors returns the resources an acceptance could inherit permissions
// from. It counts both its accepter and its organization subject, which is
// at least as much as openfga-provider's hierarchy could give it.
func ancestors(_ context.Context, object string) []string {
	name, ok := strings.CutPrefix(object, "agreements.miloapis.com/DocumentAcceptance:")
	if !ok {
		return nil
	}
	parents := map[string][]string{
		"alice-tos":       {"iam.miloapis.com/User:alice"},
		"alice-privacy":   {"iam.miloapis.com/User:alice"},
		"bob-tos":         {"iam.miloapis.com/User:bob"},
		"acme-tos-by-bob": {"iam.miloapis.com/User:bob", "resourcemanager.miloapis.com/Organization:acme"},
	}
	return parents[name]
}
