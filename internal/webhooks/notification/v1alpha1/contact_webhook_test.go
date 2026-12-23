package v1alpha1

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	notificationv1alpha1 "go.miloapis.com/milo/pkg/apis/notification/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var runtimeScheme = runtime.NewScheme()

func init() {
	utilruntime.Must(iamv1alpha1.AddToScheme(runtimeScheme))
	utilruntime.Must(notificationv1alpha1.AddToScheme(runtimeScheme))
	utilruntime.Must(resourcemanagerv1alpha1.AddToScheme(runtimeScheme))
}

func TestContactMutator_Default(t *testing.T) {
	// Prepare referenced User
	user := &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-user",
			UID:  types.UID("uid-test-user"),
		},
		Spec: iamv1alpha1.UserSpec{Email: "test@example.com"},
	}

	// Contact referencing the User
	contact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{Name: "contact-test"},
		Spec: notificationv1alpha1.ContactSpec{
			GivenName:  "Test",
			FamilyName: "User",
			Email:      "contact@example.com",
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup:  "iam.miloapis.com",
				Kind:      "User",
				Name:      user.Name,
				Namespace: "", // cluster-scoped
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(runtimeScheme).WithObjects(user).Build()
	mutator := &ContactMutator{userReader: fakeClient, scheme: runtimeScheme}

	err := mutator.Default(context.Background(), contact)
	assert.NoError(t, err, "mutator should not return error")

	// Expect owner reference to be set
	if assert.Len(t, contact.OwnerReferences, 1, "expected one owner reference") {
		ref := contact.OwnerReferences[0]
		assert.Equal(t, iamv1alpha1.SchemeGroupVersion.String(), ref.APIVersion)
		assert.Equal(t, "User", ref.Kind)
		assert.Equal(t, user.Name, ref.Name)
		assert.Equal(t, user.UID, ref.UID)
	}
}

func TestContactValidator_ValidateCreate(t *testing.T) {
	tests := map[string]struct {
		contact       *notificationv1alpha1.Contact
		seedObjects   []client.Object
		expectError   bool
		errorContains string
	}{
		"valid newsletter contact": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "newsletter"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "News",
					FamilyName: "Letter",
					Email:      "news@example.com",
				},
			},
			expectError: false,
		},
		"valid user contact": {
			contact: func() *notificationv1alpha1.Contact {
				return &notificationv1alpha1.Contact{
					ObjectMeta: metav1.ObjectMeta{Name: "user-contact"},
					Spec: notificationv1alpha1.ContactSpec{
						GivenName:  "Test",
						FamilyName: "User",
						Email:      "user@example.com",
						SubjectRef: &notificationv1alpha1.SubjectReference{
							APIGroup: "iam.miloapis.com",
							Kind:     "User",
							Name:     "test-user",
						},
					},
				}
			}(),
			seedObjects: []client.Object{&iamv1alpha1.User{
				ObjectMeta: metav1.ObjectMeta{Name: "test-user"},
				Spec:       iamv1alpha1.UserSpec{Email: "user@example.com"},
			}},
			expectError: false,
		},
		"invalid email format": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-email"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Bad",
					FamilyName: "Email",
					Email:      "not-an-email",
				},
			},
			expectError:   true,
			errorContains: "invalid email",
		},
		"invalid kind for iam api group": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "wrong-kind"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Bad",
					FamilyName: "Kind",
					Email:      "kind@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup: "iam.miloapis.com",
						Kind:     "Organization",
						Name:     "ignored",
					},
				},
			},
			expectError:   true,
			errorContains: "kind must be User",
		},
		"user not found": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "missing-user"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Miss",
					FamilyName: "User",
					Email:      "missing@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup: "iam.miloapis.com",
						Kind:     "User",
						Name:     "nonexistent",
					},
				},
			},
			expectError:   true,
			errorContains: "not found",
		},
		"user with namespace should error": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "user-with-ns"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Bad",
					FamilyName: "Namespace",
					Email:      "userns@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup:  "iam.miloapis.com",
						Kind:      "User",
						Name:      "test-user",
						Namespace: "some-namespace",
					},
				},
			},
			seedObjects:   []client.Object{&iamv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "test-user"}}},
			expectError:   true,
			errorContains: "namespace must be empty for User",
		},
		"valid organization contact": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "org-contact", Namespace: "organization-org1"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Org",
					FamilyName: "Member",
					Email:      "orgmember@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup:  "resourcemanager.miloapis.com",
						Kind:      "Organization",
						Name:      "org1",
						Namespace: "organization-org1",
					},
				},
			},
			seedObjects: []client.Object{&resourcemanagerv1alpha1.Organization{ObjectMeta: metav1.ObjectMeta{Name: "org1"}}},
			expectError: false,
		},
		"organization namespace mismatch": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "org-mismatch"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Org",
					FamilyName: "Mismatch",
					Email:      "mismatch@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup:  "resourcemanager.miloapis.com",
						Kind:      "Organization",
						Name:      "org1",
						Namespace: "wrong-namespace",
					},
				},
			},
			seedObjects:   []client.Object{&resourcemanagerv1alpha1.Organization{ObjectMeta: metav1.ObjectMeta{Name: "org1"}}},
			expectError:   true,
			errorContains: "namespace must be the organization namespace",
		},
		"organization not found": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "org-notfound"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Org",
					FamilyName: "Missing",
					Email:      "missingorg@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup:  "resourcemanager.miloapis.com",
						Kind:      "Organization",
						Name:      "org-missing",
						Namespace: "organization-org-missing",
					},
				},
			},
			expectError:   true,
			errorContains: "not found",
		},
		"valid project contact": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "proj-contact", Namespace: "organization-org1"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Proj",
					FamilyName: "Member",
					Email:      "projmember@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup:  "resourcemanager.miloapis.com",
						Kind:      "Project",
						Name:      "proj1",
						Namespace: "organization-org1",
					},
				},
			},
			seedObjects: []client.Object{
				&resourcemanagerv1alpha1.Project{
					ObjectMeta: metav1.ObjectMeta{Name: "proj1"},
					Spec:       resourcemanagerv1alpha1.ProjectSpec{OwnerRef: resourcemanagerv1alpha1.OwnerReference{Kind: "Organization", Name: "org1"}},
				},
			},
			expectError: false,
		},
		"project namespace mismatch": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "proj-mismatch"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Proj",
					FamilyName: "Mismatch",
					Email:      "projmismatch@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup:  "resourcemanager.miloapis.com",
						Kind:      "Project",
						Name:      "proj1",
						Namespace: "organization-wrong",
					},
				},
			},
			seedObjects: []client.Object{
				&resourcemanagerv1alpha1.Project{
					ObjectMeta: metav1.ObjectMeta{Name: "proj1"},
					Spec:       resourcemanagerv1alpha1.ProjectSpec{OwnerRef: resourcemanagerv1alpha1.OwnerReference{Kind: "Organization", Name: "org1"}},
				},
			},
			expectError:   true,
			errorContains: "namespace must be the project owner's namespace",
		},
		"project not found": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "proj-notfound"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Proj",
					FamilyName: "Missing",
					Email:      "missingproj@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup:  "resourcemanager.miloapis.com",
						Kind:      "Project",
						Name:      "proj-missing",
						Namespace: "organization-org1",
					},
				},
			},
			expectError:   true,
			errorContains: "not found",
		},
		"duplicate newsletter contact": {
			// An existing newsletter contact with the same email should make the new one invalid
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "newsletter-dup"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Dup",
					FamilyName: "Letter",
					Email:      "news@example.com", // same email as the seeded one
				},
			},
			// Seed an existing Contact with the same (nil) SubjectRef and email
			seedObjects: []client.Object{&notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "newsletter"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "News",
					FamilyName: "Letter",
					Email:      "news@example.com",
				},
			}},
			expectError:   true,
			errorContains: "already has this subject and email",
		},
		"duplicate email across namespaces": {
			// An existing newsletter contact with the same email in a different namespace
			// should make the new user-referenced contact invalid
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "user-contact-ns2",
					Namespace: "ns-two",
				},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Dup",
					FamilyName: "User",
					Email:      "global@example.com", // same email as the seeded one
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup: "iam.miloapis.com",
						Kind:     "User",
						Name:     "test-user",
					},
				},
			},
			seedObjects: []client.Object{
				// Existing newsletter contact in a different namespace
				&notificationv1alpha1.Contact{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "newsletter-ns1",
						Namespace: "ns-one",
					},
					Spec: notificationv1alpha1.ContactSpec{
						GivenName:  "News",
						FamilyName: "Letter",
						Email:      "global@example.com",
					},
				},
				// Backing User for the user-referenced contact
				&iamv1alpha1.User{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-user",
					},
					Spec: iamv1alpha1.UserSpec{
						Email: "user@example.com",
					},
				},
			},
			expectError:   true,
			errorContains: "already has this email in the cluster",
		},
		"duplicate user contact": {
			contact: &notificationv1alpha1.Contact{
				ObjectMeta: metav1.ObjectMeta{Name: "user-dup"},
				Spec: notificationv1alpha1.ContactSpec{
					GivenName:  "Dup",
					FamilyName: "User",
					Email:      "user@example.com",
					SubjectRef: &notificationv1alpha1.SubjectReference{
						APIGroup: "iam.miloapis.com",
						Kind:     "User",
						Name:     "test-user",
					},
				},
			},
			seedObjects: []client.Object{
				&iamv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "test-user"}, Spec: iamv1alpha1.UserSpec{Email: "test@example.com"}},
				&notificationv1alpha1.Contact{
					ObjectMeta: metav1.ObjectMeta{Name: "existing-user-contact"},
					Spec: notificationv1alpha1.ContactSpec{
						GivenName:  "Existing",
						FamilyName: "User",
						Email:      "user@example.com",
						SubjectRef: &notificationv1alpha1.SubjectReference{
							APIGroup: "iam.miloapis.com",
							Kind:     "User",
							Name:     "test-user",
						},
					},
				},
			},
			expectError:   true,
			errorContains: "already has this subject and email",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(runtimeScheme)
			// Register the composite index so MatchingFields queries work like the real manager
			builder = builder.WithIndex(&notificationv1alpha1.Contact{}, contactSpecKey, func(obj client.Object) []string {
				contact := obj.(*notificationv1alpha1.Contact)
				return []string{buildContactSpecKey(*contact)}
			})
			// Register the email index so email-based MatchingFields queries work like the real manager
			builder = builder.WithIndex(&notificationv1alpha1.Contact{}, contactEmailKey, indexContactByEmail)
			if len(tt.seedObjects) > 0 {
				builder = builder.WithObjects(tt.seedObjects...)
			}
			fakeClient := builder.Build()

			validator := &ContactValidator{Client: fakeClient, UserReader: fakeClient}
			_, err := validator.ValidateCreate(context.Background(), tt.contact)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, strings.ToLower(err.Error()), strings.ToLower(tt.errorContains))
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestContactValidator_ValidateUpdate_Duplicate(t *testing.T) {
	// Seed two contacts under same subject
	contactA := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "contact-a",
			Namespace: "ns-one",
		},
		Spec: notificationv1alpha1.ContactSpec{
			GivenName:  "A",
			FamilyName: "User",
			Email:      "a@example.com",
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: "iam.miloapis.com",
				Kind:     "User",
				Name:     "test-user",
			},
		},
	}

	contactBOriginal := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "contact-b",
			Namespace: "ns-two",
		},
		Spec: notificationv1alpha1.ContactSpec{
			GivenName:  "B",
			FamilyName: "User",
			Email:      "b@example.com",
			SubjectRef: &notificationv1alpha1.SubjectReference{
				APIGroup: "iam.miloapis.com",
				Kind:     "User",
				Name:     "test-user",
			},
		},
	}

	// New version of contactB with duplicate email
	contactBUpdated := contactBOriginal.DeepCopy()
	contactBUpdated.Spec.Email = "a@example.com"

	// User resource so validation passes user existence
	user := &iamv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "test-user"}, Spec: iamv1alpha1.UserSpec{Email: "user@example.com"}}

	// Build fake client with indexes
	builder := fake.NewClientBuilder().WithScheme(runtimeScheme).WithObjects(user, contactA, contactBOriginal)
	builder = builder.WithIndex(&notificationv1alpha1.Contact{}, contactSpecKey, func(obj client.Object) []string {
		c := obj.(*notificationv1alpha1.Contact)
		return []string{buildContactSpecKey(*c)}
	})
	builder = builder.WithIndex(&notificationv1alpha1.Contact{}, contactEmailKey, indexContactByEmail)
	fakeClient := builder.Build()

	validator := &ContactValidator{Client: fakeClient, UserReader: fakeClient}

	_, err := validator.ValidateUpdate(context.Background(), contactBOriginal, contactBUpdated)

	assert.Error(t, err, "expected duplicate validation error on update")
	assert.Contains(t, strings.ToLower(err.Error()), "already has this email in the same contact cluster")
}

const ownershipUserEmail = "owner@example.com"

func ownershipUser() *iamv1alpha1.User {
	return &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "test-user", UID: "uid-test-user"},
		Spec:       iamv1alpha1.UserSpec{Email: ownershipUserEmail},
	}
}

// ownershipContact returns a Contact that names userName, or nobody when it is empty.
func ownershipContact(name, userName, email string) *notificationv1alpha1.Contact {
	contact := &notificationv1alpha1.Contact{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       notificationv1alpha1.ContactSpec{Email: email},
	}
	if userName != "" {
		contact.Spec.SubjectRef = &notificationv1alpha1.SubjectReference{APIGroup: "iam.miloapis.com", Kind: "User", Name: userName}
	}
	return contact
}

// newOwnershipValidator returns a validator whose cached client holds the Contacts and no User: Users must be read
// with the live reader.
func newOwnershipValidator(users client.Reader, contacts ...client.Object) *ContactValidator {
	return &ContactValidator{
		Client: fake.NewClientBuilder().WithScheme(runtimeScheme).WithObjects(contacts...).
			WithIndex(&notificationv1alpha1.Contact{}, contactEmailKey, indexContactByEmail).
			WithIndex(&notificationv1alpha1.Contact{}, contactSpecKey, func(obj client.Object) []string {
				return []string{buildContactSpecKey(*obj.(*notificationv1alpha1.Contact))}
			}).Build(),
		UserReader: users,
	}
}

func liveUsers(users ...client.Object) client.Reader {
	return fake.NewClientBuilder().WithScheme(runtimeScheme).WithObjects(users...).Build()
}

func unreadableUsers() client.Reader {
	return fake.NewClientBuilder().WithScheme(runtimeScheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("connection refused")
		},
	}).Build()
}

func requireRefused(t *testing.T, err error, fieldPath string) {
	t.Helper()
	require.True(t, apierrors.IsInvalid(err), "got %v", err)
	require.Contains(t, err.Error(), fieldPath)
	require.NotContains(t, err.Error(), ownershipUserEmail)
}

func TestContactValidator_CreateRequiresUserEmail(t *testing.T) {
	ctx := context.Background()
	for name, email := range map[string]string{
		"same email":     ownershipUserEmail,
		"another case":   "Owner@Example.COM",
		"outside spaces": " owner@example.com ",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newOwnershipValidator(liveUsers(ownershipUser())).ValidateCreate(ctx, ownershipContact("c", "test-user", email))
			require.NoError(t, err)
		})
	}
	t.Run("another email", func(t *testing.T) {
		_, err := newOwnershipValidator(liveUsers(ownershipUser())).ValidateCreate(ctx, ownershipContact("c", "test-user", "stranger@example.com"))
		requireRefused(t, err, "spec.email")
	})
	t.Run("User missing", func(t *testing.T) {
		_, err := newOwnershipValidator(liveUsers()).ValidateCreate(ctx, ownershipContact("c", "test-user", "stranger@example.com"))
		requireRefused(t, err, "spec.subject.name")
	})
	t.Run("User unreadable", func(t *testing.T) {
		_, err := newOwnershipValidator(unreadableUsers()).ValidateCreate(ctx, ownershipContact("c", "test-user", ownershipUserEmail))
		require.True(t, apierrors.IsInternalError(err), "got %v", err)
	})
	t.Run("email that differs from another Contact's only in case", func(t *testing.T) {
		_, err := newOwnershipValidator(liveUsers(), ownershipContact("a", "", "news@example.com")).ValidateCreate(ctx, ownershipContact("c", "", "News@example.com"))
		requireRefused(t, err, "spec.email")
	})
}

func TestContactMutator_UserMissingOrUnreadable(t *testing.T) {
	contact := ownershipContact("c", "test-user", ownershipUserEmail)
	missing := &ContactMutator{userReader: liveUsers(), scheme: runtimeScheme}
	require.NoError(t, missing.Default(context.Background(), contact), "the validator reports a missing User")
	require.Empty(t, contact.OwnerReferences)

	unreadable := &ContactMutator{userReader: unreadableUsers(), scheme: runtimeScheme}
	require.True(t, apierrors.IsInternalError(unreadable.Default(context.Background(), contact)))
}

func TestContactValidator_UpdateRequiresUserEmail(t *testing.T) {
	ctx := context.Background()
	const stranger = "stranger@example.com"
	setEmail := func(email string) func(*notificationv1alpha1.Contact) {
		return func(c *notificationv1alpha1.Contact) { c.Spec.Email = email }
	}
	setSubject := func(c *notificationv1alpha1.Contact) {
		c.Spec.SubjectRef = ownershipContact("", "test-user", "").Spec.SubjectRef
	}
	// Updates that change neither the address nor set a subject. No Contact may ever refuse them.
	unrelated := map[string]func(*notificationv1alpha1.Contact){
		"names":          func(c *notificationv1alpha1.Contact) { c.Spec.GivenName, c.Spec.FamilyName = "New", "Name" },
		"labels":         func(c *notificationv1alpha1.Contact) { c.Labels = map[string]string{"a": "b"} },
		"finalizers":     func(c *notificationv1alpha1.Contact) { c.Finalizers = []string{"example.com/hold"} },
		"clears subject": func(c *notificationv1alpha1.Contact) { c.Spec.SubjectRef = nil },
		"case of email":  func(c *notificationv1alpha1.Contact) { c.Spec.Email = strings.ToUpper(c.Spec.Email) },
	}
	for state, existing := range map[string]struct {
		users    client.Reader
		contacts []client.Object // the first is the one updated
	}{
		"mismatched":      {liveUsers(ownershipUser()), []client.Object{ownershipContact("c", "test-user", stranger)}},
		"User missing":    {liveUsers(), []client.Object{ownershipContact("c", "test-user", stranger)}},
		"User unreadable": {unreadableUsers(), []client.Object{ownershipContact("c", "test-user", stranger)}},
		"case duplicates of one User": {liveUsers(ownershipUser()), []client.Object{
			ownershipContact("c", "test-user", "Owner@example.com"), ownershipContact("d", "test-user", ownershipUserEmail),
		}},
		"case duplicate newsletter": {liveUsers(ownershipUser()), []client.Object{
			ownershipContact("c", "test-user", "Owner@example.com"), ownershipContact("d", "", ownershipUserEmail),
		}},
	} {
		for change, apply := range unrelated {
			t.Run(state+"/"+change, func(t *testing.T) {
				before := existing.contacts[0].(*notificationv1alpha1.Contact)
				after := before.DeepCopy()
				apply(after)
				_, err := newOwnershipValidator(existing.users, existing.contacts...).ValidateUpdate(ctx, before, after)
				require.NoError(t, err)
			})
		}
	}

	for name, tt := range map[string]struct {
		users   client.Reader
		before  *notificationv1alpha1.Contact
		change  func(*notificationv1alpha1.Contact)
		refused string // field path, empty when allowed
	}{
		"corrects the email":        {liveUsers(ownershipUser()), ownershipContact("c", "test-user", stranger), setEmail("Owner@example.com"), ""},
		"to another wrong email":    {liveUsers(ownershipUser()), ownershipContact("c", "test-user", stranger), setEmail("other@example.com"), "spec.email"},
		"from the User's email":     {liveUsers(ownershipUser()), ownershipContact("c", "test-user", ownershipUserEmail), setEmail(stranger), "spec.email"},
		"email, User missing":       {liveUsers(), ownershipContact("c", "test-user", stranger), setEmail("other@example.com"), "spec.subject.name"},
		"sets the subject":          {liveUsers(ownershipUser()), ownershipContact("c", "", ownershipUserEmail), setSubject, ""},
		"sets a wrong subject":      {liveUsers(ownershipUser()), ownershipContact("c", "", stranger), setSubject, "spec.email"},
		"sets a missing subject":    {liveUsers(), ownershipContact("c", "", stranger), setSubject, "spec.subject.name"},
		"email of a Contact alone":  {liveUsers(), ownershipContact("c", "", stranger), setEmail("other@example.com"), ""},
		"clears subject, new email": {liveUsers(ownershipUser()), ownershipContact("c", "test-user", stranger), func(c *notificationv1alpha1.Contact) { c.Spec.SubjectRef, c.Spec.Email = nil, "other@example.com" }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			after := tt.before.DeepCopy()
			tt.change(after)
			_, err := newOwnershipValidator(tt.users, tt.before).ValidateUpdate(ctx, tt.before, after)
			if tt.refused == "" {
				require.NoError(t, err)
				return
			}
			requireRefused(t, err, tt.refused)
		})
	}

	t.Run("User unreadable", func(t *testing.T) {
		before := ownershipContact("c", "", ownershipUserEmail)
		after := before.DeepCopy()
		setSubject(after)
		_, err := newOwnershipValidator(unreadableUsers(), before).ValidateUpdate(ctx, before, after)
		require.True(t, apierrors.IsInternalError(err), "got %v", err)
	})
}
