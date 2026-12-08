package v1alpha1

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"go.miloapis.com/milo/internal/agreements"
	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

var (
	now        = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	clock      = func() time.Time { return now }
	testScheme = func() *runtime.Scheme {
		s := runtime.NewScheme()
		utilruntime.Must(agreementsv1alpha1.AddToScheme(s))
		utilruntime.Must(iamv1alpha1.AddToScheme(s))
		utilruntime.Must(resourcemanagerv1alpha1.AddToScheme(s))
		return s
	}()
)

// newReader returns a fake API server reader that answers the same field
// selectors the webhooks send.
func newReader(objs ...client.Object) client.Reader {
	return newStore(objs...)
}

// newStore is newReader that can also write, standing in for the API server's
// storage, which refuses a second object with the same name.
func newStore(objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(testScheme).WithObjects(objs...).
		WithIndex(&agreementsv1alpha1.DocumentRevision{}, documentRefField, func(o client.Object) []string {
			return []string{o.(*agreementsv1alpha1.DocumentRevision).Spec.DocumentRef.Name}
		}).
		WithIndex(&resourcemanagerv1alpha1.OrganizationMembership{}, membershipUserField, func(o client.Object) []string {
			return []string{o.(*resourcemanagerv1alpha1.OrganizationMembership).Spec.UserRef.Name}
		}).
		Build()
}

const termsText = "# Terms of Service\n"

func document(name string) *agreementsv1alpha1.Document {
	d := &agreementsv1alpha1.Document{}
	d.Name = name
	d.Spec.Title = "Terms of Service"
	d.Spec.DocumentType = "TermsOfService"
	d.Spec.RequiresAcceptance = true
	return d
}

func revision(name string, v agreementsv1alpha1.DocumentVersion, effective time.Time) *agreementsv1alpha1.DocumentRevision {
	r := &agreementsv1alpha1.DocumentRevision{}
	r.Name = name
	r.Spec = agreementsv1alpha1.DocumentRevisionSpec{
		DocumentRef:   agreementsv1alpha1.DocumentReference{Name: "terms-of-service"},
		Version:       v,
		EffectiveDate: metav1.NewTime(effective),
		Content:       agreementsv1alpha1.DocumentRevisionContent{Format: agreementsv1alpha1.ContentFormatMarkdown, Data: termsText + string(v)},
		ExpectedSubjectKinds: []agreementsv1alpha1.SubjectKind{
			{APIGroup: "iam.miloapis.com", Kind: "User"},
			{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization"},
		},
		ExpectedAccepterKinds: []agreementsv1alpha1.AccepterKind{{APIGroup: "iam.miloapis.com", Kind: "User"}},
	}
	return r
}

func user(name string) *iamv1alpha1.User {
	u := &iamv1alpha1.User{}
	u.Name = name
	return u
}

func organization(name string) *resourcemanagerv1alpha1.Organization {
	o := &resourcemanagerv1alpha1.Organization{}
	o.Name = name
	return o
}

const (
	ownerRole          = "resourcemanager.miloapis.com-organizationowner"
	ownerRoleNamespace = "milo-system"
)

func membership(org, userName string, roles ...resourcemanagerv1alpha1.RoleReference) *resourcemanagerv1alpha1.OrganizationMembership {
	m := &resourcemanagerv1alpha1.OrganizationMembership{}
	m.Name = "member-" + userName
	m.Namespace = "organization-" + org
	m.Spec.OrganizationRef.Name = org
	m.Spec.UserRef.Name = userName
	m.Spec.Roles = roles
	return m
}

// ownerOf returns a membership that grants the organization owner role.
func ownerOf(org, userName string) *resourcemanagerv1alpha1.OrganizationMembership {
	return membership(org, userName,
		resourcemanagerv1alpha1.RoleReference{Name: "viewer", Namespace: ownerRoleNamespace},
		resourcemanagerv1alpha1.RoleReference{Name: ownerRole, Namespace: ownerRoleNamespace})
}

// acceptance returns a complete acceptance of rev by u1 for themselves, as the
// mutator would leave it.
func acceptance(rev *agreementsv1alpha1.DocumentRevision) *agreementsv1alpha1.DocumentAcceptance {
	subject := agreementsv1alpha1.SubjectReference{APIGroup: "iam.miloapis.com", Kind: "User", Name: "u1"}
	at := metav1.NewTime(now)
	a := &agreementsv1alpha1.DocumentAcceptance{}
	a.Name = agreementsv1alpha1.AcceptanceName(rev.Name, subject, "u1")
	a.Spec = agreementsv1alpha1.DocumentAcceptanceSpec{
		DocumentRevisionRef: agreementsv1alpha1.DocumentRevisionReference{
			Name:        rev.Name,
			Version:     rev.Spec.Version,
			ContentHash: agreementsv1alpha1.ContentHash(rev.Spec.Content.Data),
		},
		SubjectRef:  subject,
		AccepterRef: &agreementsv1alpha1.AccepterReference{APIGroup: "iam.miloapis.com", Kind: "User", Name: "u1"},
		AcceptedAt:  &at,
		Context:     agreementsv1alpha1.AcceptanceContext{Method: agreementsv1alpha1.AcceptanceMethodWeb},
		Signature:   agreementsv1alpha1.AcceptanceSignature{Type: agreementsv1alpha1.SignatureTypeCheckbox},
	}
	return a
}

// expectErr fails unless err matches: nil when want is "", or an error whose
// message contains want.
func expectErr(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Errorf("refused: %v", err)
	case want != "" && err == nil:
		t.Errorf("allowed, want an error containing %q", want)
	case want != "" && !strings.Contains(err.Error(), want):
		t.Errorf("got %q, want an error containing %q", err.Error(), want)
	}
}

func TestDocumentMutatorSetsRestricted(t *testing.T) {
	m := &DocumentMutator{}

	d := document("terms-of-service")
	d.Spec.Restricted = true // a client can't set it on its own
	if err := m.Default(context.Background(), d); err != nil || d.Spec.Restricted {
		t.Errorf("without appliesTo: restricted = %v, err = %v; want false", d.Spec.Restricted, err)
	}

	d.Spec.AppliesTo = &agreementsv1alpha1.DocumentAppliesTo{Organizations: []string{"acme"}}
	if err := m.Default(context.Background(), d); err != nil || !d.Spec.Restricted {
		t.Errorf("with appliesTo: restricted = %v, err = %v; want true", d.Spec.Restricted, err)
	}
}

func TestDocumentValidator(t *testing.T) {
	ctx := context.Background()
	v := &DocumentValidator{Reader: newReader()}

	_, err := v.ValidateCreate(ctx, document("terms-of-service"))
	expectErr(t, err, "")

	withAppliesTo := document("acme-msa")
	withAppliesTo.Spec.AppliesTo = &agreementsv1alpha1.DocumentAppliesTo{Organizations: []string{"acme"}}
	_, err = v.ValidateCreate(ctx, withAppliesTo)
	expectErr(t, err, "spec.appliesTo.organizations: Forbidden: customer-specific agreements aren't supported yet")

	withSupersedes := document("acme-msa")
	withSupersedes.Spec.Supersedes = &agreementsv1alpha1.DocumentReference{Name: "terms-of-service"}
	_, err = v.ValidateUpdate(ctx, document("acme-msa"), withSupersedes)
	expectErr(t, err, "spec.supersedes: Forbidden")

	_, err = v.ValidateDelete(ctx, document("terms-of-service"))
	expectErr(t, err, "")

	withRevision := &DocumentValidator{Reader: newReader(revision("terms-of-service-v1-0-0", "v1.0.0", now))}
	_, err = withRevision.ValidateDelete(ctx, document("terms-of-service"))
	expectErr(t, err, `has 1 revision(s), such as "terms-of-service-v1-0-0"`)
	if !apierrors.IsForbidden(err) {
		t.Errorf("delete with revisions: want Forbidden, got %v", err)
	}
}

func TestDocumentRevisionMutatorCopiesRestricted(t *testing.T) {
	restricted := document("terms-of-service")
	restricted.Spec.Restricted = true
	m := &DocumentRevisionMutator{Reader: newReader(restricted)}

	r := revision("terms-of-service-v1-0-0", "v1.0.0", now)
	if err := m.Default(context.Background(), r); err != nil || !r.Spec.Restricted {
		t.Errorf("restricted = %v, err = %v; want true, copied from the document", r.Spec.Restricted, err)
	}

	orphan := revision("other-v1-0-0", "v1.0.0", now)
	orphan.Spec.DocumentRef.Name = "missing"
	orphan.Spec.Restricted = true
	if err := m.Default(context.Background(), orphan); err != nil || orphan.Spec.Restricted {
		t.Errorf("missing document: restricted = %v, err = %v; want false and no error", orphan.Spec.Restricted, err)
	}
}

func TestDocumentRevisionValidator(t *testing.T) {
	ctx := context.Background()
	v1 := revision("terms-of-service-v1-0-0", "v1.0.0", now.Add(-time.Hour))
	v := &DocumentRevisionValidator{Reader: newReader(document("terms-of-service"), v1)}

	cases := map[string]struct {
		rev     *agreementsv1alpha1.DocumentRevision
		wantErr string
	}{
		"higher version":     {revision("terms-of-service-v2-0-0", "v2.0.0", now), ""},
		"numerically higher": {revision("terms-of-service-v1-10-0", "v1.10.0", now), ""},
		"same version":       {revision("terms-of-service-v1-0-0", "v1.0.0", now), `must be higher than v1.0.0, the highest version of document "terms-of-service"`},
		"lower version":      {revision("terms-of-service-v0-9-0", "v0.9.0", now), "must be higher than v1.0.0"},
		"missing document": {func() *agreementsv1alpha1.DocumentRevision {
			r := revision("missing-v1-0-0", "v1.0.0", now)
			r.Spec.DocumentRef.Name = "missing"
			return r
		}(), `spec.documentRef.name: Not found: "missing"`},
		"name too long for acceptances": {func() *agreementsv1alpha1.DocumentRevision {
			doc := strings.Repeat("a", 240)
			r := revision(doc+"-v3-0-0", "v3.0.0", now)
			r.Spec.DocumentRef.Name = doc
			return r
		}(), "metadata.name: Too long"},
		"name with a suffix": {revision("terms-of-service-v2-0-0-again", "v2.0.0", now),
			`metadata.name: Invalid value: "terms-of-service-v2-0-0-again": must be "terms-of-service-v2-0-0"`},
		"name for another version": {revision("terms-of-service-v3-0-0", "v2.0.0", now),
			`must be "terms-of-service-v2-0-0"`},
		"name for another document": {revision("privacy-policy-v2-0-0", "v2.0.0", now),
			`must be "terms-of-service-v2-0-0"`},
		"generateName": {func() *agreementsv1alpha1.DocumentRevision {
			r := revision("terms-of-service-x7k2p", "v2.0.0", now)
			r.GenerateName = "terms-of-service-"
			return r
		}(), `metadata.generateName: Forbidden: a revision's name is fixed by its document and version; leave generateName unset and set metadata.name to "terms-of-service-v2-0-0"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := v.ValidateCreate(ctx, c.rev)
			expectErr(t, err, c.wantErr)
		})
	}

	// Deletes are refused whether or not an acceptance names the revision,
	// and the refusal says how to replace it instead.
	for _, r := range []*agreementsv1alpha1.DocumentRevision{v1, revision("terms-of-service-v9-0-0", "v9.0.0", now.Add(time.Hour))} {
		_, err := v.ValidateDelete(ctx, r)
		expectErr(t, err, "revisions are permanent records of what users accepted and can't be deleted; to replace this one, publish a higher version whose effectiveDate is no later than "+r.Spec.EffectiveDate.UTC().Format(time.RFC3339))
		if !apierrors.IsForbidden(err) {
			t.Errorf("delete: want Forbidden, got %v", err)
		}
	}
}

// TestOverlappingPublishesStoreOneRevision is the regression test for two
// publishes of one document and version racing. Both read the revision list
// before either is stored, so both pass the version check; only the name
// rule, enforced by storage, keeps the second out.
func TestOverlappingPublishesStoreOneRevision(t *testing.T) {
	ctx := context.Background()
	v1 := revision("terms-of-service-v1-0-0", "v1.0.0", now.Add(-time.Hour))

	t.Run("different requested names", func(t *testing.T) {
		snapshot := &DocumentRevisionValidator{Reader: newReader(document("terms-of-service"), v1)}
		store := newStore(document("terms-of-service"), v1)
		stored := 0
		for _, name := range []string{"terms-of-service-v2-0-0", "terms-of-service-v2-0-0-retry", "tos-v2"} {
			r := revision(name, "v2.0.0", now)
			if _, err := snapshot.ValidateCreate(ctx, r); err != nil {
				continue
			}
			if err := store.Create(ctx, r); err != nil {
				t.Fatalf("create %s: %v", name, err)
			}
			stored++
		}
		assertOneRevision(t, store, stored)
	})

	t.Run("racing publishes", func(t *testing.T) {
		store := newStore(document("terms-of-service"), v1)
		// Every publisher is admitted against the list as it stood before
		// any of them was stored, so the version check can't tell them
		// apart. Half ask for a name of their own; admission must refuse
		// those, and storage must refuse all but one of the rest.
		snapshot := &DocumentRevisionValidator{Reader: newReader(document("terms-of-service"), v1)}
		const publishers = 20
		var (
			wg            sync.WaitGroup
			mu            sync.Mutex
			stored        int
			alreadyExists int
			refused       int
		)
		start := make(chan struct{})
		for i := 0; i < publishers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				name := agreementsv1alpha1.RevisionName("terms-of-service", "v2.0.0")
				if i%2 == 1 {
					name = fmt.Sprintf("terms-of-service-v2-0-0-publisher-%d", i)
				}
				r := revision(name, "v2.0.0", now)
				r.Spec.Content.Data = fmt.Sprintf("publisher %d", i)
				if _, err := snapshot.ValidateCreate(ctx, r); err != nil {
					mu.Lock()
					refused++
					mu.Unlock()
					if i%2 == 0 {
						t.Errorf("publisher %d refused in admission: %v", i, err)
					}
					return
				}
				<-start
				err := store.Create(ctx, r)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					stored++
				case apierrors.IsAlreadyExists(err):
					alreadyExists++
				default:
					t.Errorf("publisher %d: %v", i, err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if refused != publishers/2 || alreadyExists != publishers/2-1 {
			t.Errorf("%d refused in admission and %d got AlreadyExists, want %d and %d",
				refused, alreadyExists, publishers/2, publishers/2-1)
		}
		assertOneRevision(t, store, stored)
	})

	t.Run("a publish after the first is stored", func(t *testing.T) {
		store := newStore(document("terms-of-service"), v1, revision("terms-of-service-v2-0-0", "v2.0.0", now))
		live := &DocumentRevisionValidator{Reader: store}
		_, err := live.ValidateCreate(ctx, revision("terms-of-service-v2-0-0", "v2.0.0", now))
		expectErr(t, err, "must be higher than v2.0.0")
	})
}

// assertOneRevision checks that storage holds exactly one v2.0.0 revision of
// the document, and that HighestRevision picks it without ambiguity.
func assertOneRevision(t *testing.T, store client.Client, stored int) {
	t.Helper()
	if stored != 1 {
		t.Errorf("%d publishes were stored, want 1", stored)
	}
	revisions, err := listRevisions(context.Background(), store, "terms-of-service")
	if err != nil {
		t.Fatal(err)
	}
	highest, err := agreements.HighestRevision(revisions)
	if err != nil {
		t.Fatalf("HighestRevision: %v", err)
	}
	if highest.Name != "terms-of-service-v2-0-0" || len(revisions) != 2 {
		t.Errorf("highest = %s of %d revisions, want terms-of-service-v2-0-0 of 2", highest.Name, len(revisions))
	}
}

func admissionContext(userInfo authenticationv1.UserInfo) context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Create, UserInfo: userInfo},
	})
}

func TestDocumentAcceptanceMutator(t *testing.T) {
	rev := revision("terms-of-service-v1-0-0", "v1.0.0", now)
	m := &DocumentAcceptanceMutator{Reader: newReader(rev), Now: clock}

	userContext := authenticationv1.UserInfo{
		UID: "staff-1",
		Extra: map[string]authenticationv1.ExtraValue{
			iamv1alpha1.ParentAPIGroupExtraKey: {"iam.miloapis.com"},
			iamv1alpha1.ParentKindExtraKey:     {"User"},
			iamv1alpha1.ParentNameExtraKey:     {"u1"},
		},
	}
	orgContext := authenticationv1.UserInfo{
		UID: "u2",
		Extra: map[string]authenticationv1.ExtraValue{
			iamv1alpha1.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"},
			iamv1alpha1.ParentKindExtraKey:     {"Organization"},
			iamv1alpha1.ParentNameExtraKey:     {"acme"},
		},
	}
	cases := map[string]struct {
		userInfo     authenticationv1.UserInfo
		wantAccepter string
	}{
		"user context uses the user in the path":    {userContext, "u1"},
		"organization context uses the caller's ID": {orgContext, "u2"},
		"platform context uses the caller's ID":     {authenticationv1.UserInfo{UID: "u3"}, "u3"},
		"a caller with no user ID leaves it empty":  {authenticationv1.UserInfo{Username: "system:serviceaccount:x"}, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			a := acceptance(rev)
			a.Spec.AccepterRef = nil
			a.Spec.DocumentRevisionRef.ContentHash = ""
			backdated := metav1.NewTime(now.Add(-30 * 24 * time.Hour))
			a.Spec.AcceptedAt = &backdated

			if err := m.Default(admissionContext(c.userInfo), a); err != nil {
				t.Fatalf("Default: %v", err)
			}
			got := ""
			if a.Spec.AccepterRef != nil {
				got = a.Spec.AccepterRef.Name
				if a.Spec.AccepterRef.APIGroup != "iam.miloapis.com" || a.Spec.AccepterRef.Kind != "User" {
					t.Errorf("accepterRef = %+v, want an iam.miloapis.com User", a.Spec.AccepterRef)
				}
			}
			if got != c.wantAccepter {
				t.Errorf("accepter = %q, want %q", got, c.wantAccepter)
			}
			if !a.Spec.AcceptedAt.Time.Equal(now) {
				t.Errorf("acceptedAt = %v, want the server time %v", a.Spec.AcceptedAt, now)
			}
			if want := agreementsv1alpha1.ContentHash(rev.Spec.Content.Data); a.Spec.DocumentRevisionRef.ContentHash != want {
				t.Errorf("contentHash = %q, want %q filled from the revision", a.Spec.DocumentRevisionRef.ContentHash, want)
			}
		})
	}

	t.Run("keeps a client's accepter and hash", func(t *testing.T) {
		a := acceptance(rev)
		a.Spec.AccepterRef.Name = "u9"
		a.Spec.DocumentRevisionRef.ContentHash = agreementsv1alpha1.ContentHash("other text")
		if err := m.Default(admissionContext(userContext), a); err != nil {
			t.Fatal(err)
		}
		if a.Spec.AccepterRef.Name != "u9" {
			t.Errorf("accepter = %q, want the client's u9 (the owner rule judges it)", a.Spec.AccepterRef.Name)
		}
		if a.Spec.DocumentRevisionRef.ContentHash != agreementsv1alpha1.ContentHash("other text") {
			t.Error("the client's hash was replaced; the validator must see it to compare")
		}
	})
}

// inContext returns a request context whose caller is userID, in the context
// of the given parent kind and name, or in the platform context when kind is
// empty.
func inContext(userID, group, kind, name string) context.Context {
	info := authenticationv1.UserInfo{UID: userID}
	if kind != "" {
		info.Extra = map[string]authenticationv1.ExtraValue{
			iamv1alpha1.ParentAPIGroupExtraKey: {group},
			iamv1alpha1.ParentKindExtraKey:     {kind},
			iamv1alpha1.ParentNameExtraKey:     {name},
		}
	}
	return admissionContext(info)
}

func TestDocumentAcceptanceValidator(t *testing.T) {
	ctx := inContext("u1", "iam.miloapis.com", "User", "u1")
	v1 := revision("terms-of-service-v1-0-0", "v1.0.0", now.Add(-48*time.Hour))
	v2 := revision("terms-of-service-v2-0-0", "v2.0.0", now.Add(-time.Hour))     // current
	v3 := revision("terms-of-service-v3-0-0", "v3.0.0", now.Add(7*24*time.Hour)) // scheduled
	v := &DocumentAcceptanceValidator{
		Reader: newReader(document("terms-of-service"), v1, v2, v3,
			user("u1"), user("u2"), user("u3"), organization("acme"),
			ownerOf("acme", "u1"), membership("acme", "u3", resourcemanagerv1alpha1.RoleReference{Name: "viewer"})),
		Now:                clock,
		OwnerRoleName:      ownerRole,
		OwnerRoleNamespace: ownerRoleNamespace,
	}

	forOrg := func(org string) *agreementsv1alpha1.DocumentAcceptance {
		a := acceptance(v2)
		a.Spec.SubjectRef = agreementsv1alpha1.SubjectReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization", Name: org}
		a.Name = agreementsv1alpha1.AcceptanceName(v2.Name, a.Spec.SubjectRef, "u1")
		return a
	}
	renamed := func(a *agreementsv1alpha1.DocumentAcceptance) *agreementsv1alpha1.DocumentAcceptance {
		a.Name = agreementsv1alpha1.AcceptanceName(a.Spec.DocumentRevisionRef.Name, a.Spec.SubjectRef, a.Spec.AccepterRef.Name)
		return a
	}

	cases := map[string]struct {
		acc     *agreementsv1alpha1.DocumentAcceptance
		wantErr string
	}{
		"current revision":            {acceptance(v2), ""},
		"scheduled later revision":    {acceptance(v3), ""},
		"outdated revision":           {acceptance(v1), `revision v1.0.0 of document "terms-of-service" is outdated; accept the current revision "terms-of-service-v2-0-0" (v2.0.0) instead`},
		"for an organization it owns": {forOrg("acme"), ""},
		"for an organization it's a plain member of": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := forOrg("acme")
			a.Spec.AccepterRef.Name = "u3"
			return renamed(a)
		}(), `user "u3" is a member of organization "acme" but doesn't hold its owner role (milo-system/resourcemanager.miloapis.com-organizationowner)`},
		"for an organization it isn't a member of": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := forOrg("acme")
			a.Spec.AccepterRef.Name = "u2"
			return renamed(a)
		}(), `user "u2" isn't a member of organization "acme"`},
		"for a missing organization": {forOrg("missing"), `spec.subjectRef.name: Not found: "missing"`},
		"wrong name": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := acceptance(v2)
			a.Name = "my-acceptance"
			return a
		}(), `metadata.name: Invalid value: "my-acceptance": must be "terms-of-service-v2-0-0-`},
		"wrong content hash": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := acceptance(v2)
			a.Spec.DocumentRevisionRef.ContentHash = agreementsv1alpha1.ContentHash("old text")
			return a
		}(), `spec.documentRevisionRef.contentHash: Invalid value`},
		"wrong version": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := acceptance(v2)
			a.Spec.DocumentRevisionRef.Version = "v1.0.0"
			return a
		}(), `revision "terms-of-service-v2-0-0" is version v2.0.0`},
		"missing revision": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := acceptance(v2)
			a.Spec.DocumentRevisionRef.Name = "terms-of-service-v9-0-0"
			return renamed(a)
		}(), `spec.documentRevisionRef.name: Not found`},
		"for another user": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := acceptance(v2)
			a.Spec.SubjectRef.Name = "u2"
			return renamed(a)
		}(), "a user can accept only on their own behalf"},
		"missing accepter user": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := acceptance(v2)
			a.Spec.SubjectRef.Name = "ghost"
			a.Spec.AccepterRef.Name = "ghost"
			return renamed(a)
		}(), `spec.accepterRef.name: Not found: "ghost"`},
		"no accepter": {func() *agreementsv1alpha1.DocumentAcceptance {
			a := acceptance(v2)
			a.Spec.AccepterRef = nil
			return a
		}(), "the request doesn't identify a user"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := v.ValidateCreate(ctx, c.acc)
			expectErr(t, err, c.wantErr)
		})
	}

	t.Run("in the organization's context, only an owner", func(t *testing.T) {
		orgCtx := func(caller string) context.Context {
			return inContext(caller, "resourcemanager.miloapis.com", "Organization", "acme")
		}
		_, err := v.ValidateCreate(orgCtx("u1"), forOrg("acme"))
		expectErr(t, err, "")
		a := forOrg("acme")
		a.Spec.AccepterRef.Name = "u3"
		_, err = v.ValidateCreate(orgCtx("u3"), renamed(a))
		expectErr(t, err, `doesn't hold its owner role`)
	})

	t.Run("in the platform context, for any existing user", func(t *testing.T) {
		platform := inContext("crm-service", "", "", "")
		for _, accepter := range []string{"u1", "u2", "u3"} {
			a := forOrg("acme")
			a.Spec.AccepterRef.Name = accepter
			_, err := v.ValidateCreate(platform, renamed(a))
			expectErr(t, err, "")
		}
		a := forOrg("acme")
		a.Spec.AccepterRef.Name = "ghost"
		_, err := v.ValidateCreate(platform, renamed(a))
		expectErr(t, err, `spec.accepterRef.name: Not found: "ghost"`)
		_, err = v.ValidateCreate(platform, forOrg("missing"))
		expectErr(t, err, `spec.subjectRef.name: Not found: "missing"`)
	})

	t.Run("owner role not configured", func(t *testing.T) {
		unset := *v
		unset.OwnerRoleName = ""
		_, err := unset.ValidateCreate(ctx, forOrg("acme"))
		expectErr(t, err, "the organization owner role isn't configured")
	})

	t.Run("no admission request", func(t *testing.T) {
		_, err := v.ValidateCreate(context.Background(), acceptance(v2))
		expectErr(t, err, "reading the admission request")
	})

	t.Run("subject kind the revision doesn't expect", func(t *testing.T) {
		userOnly := revision("user-terms-v1-0-0", "v1.0.0", now.Add(-time.Hour))
		userOnly.Spec.DocumentRef.Name = "user-terms"
		userOnly.Spec.ExpectedSubjectKinds = []agreementsv1alpha1.SubjectKind{{APIGroup: "iam.miloapis.com", Kind: "User"}}
		v := &DocumentAcceptanceValidator{Reader: newReader(userOnly, user("u1"), organization("acme"), ownerOf("acme", "u1")), Now: clock}
		a := acceptance(userOnly)
		a.Spec.SubjectRef = agreementsv1alpha1.SubjectReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization", Name: "acme"}
		_, err := v.ValidateCreate(ctx, renamed(a))
		expectErr(t, err, `spec.subjectRef: Unsupported value: "resourcemanager.miloapis.com/Organization": supported values: "iam.miloapis.com/User"`)
	})

	t.Run("only a scheduled revision exists", func(t *testing.T) {
		future := revision("terms-of-service-v1-0-0", "v1.0.0", now.Add(time.Hour))
		v := &DocumentAcceptanceValidator{Reader: newReader(future, user("u1")), Now: clock}
		_, err := v.ValidateCreate(ctx, acceptance(future))
		expectErr(t, err, "")
	})

	_, err := v.ValidateDelete(ctx, acceptance(v2))
	expectErr(t, err, "acceptances are permanent records")
	if !apierrors.IsForbidden(err) {
		t.Errorf("delete: want Forbidden, got %v", err)
	}
}
