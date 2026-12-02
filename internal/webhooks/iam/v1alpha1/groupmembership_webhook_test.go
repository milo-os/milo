package v1alpha1

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	iamv1alpha1 "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newGroupMembership(name, namespace, user, group, groupNamespace string) *iamv1alpha1.GroupMembership {
	return &iamv1alpha1.GroupMembership{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: iamv1alpha1.GroupMembershipSpec{
			UserRef: iamv1alpha1.UserReference{Name: user},
			GroupRef: iamv1alpha1.GroupReference{
				Name:      group,
				Namespace: groupNamespace,
			},
		},
	}
}

func newUser(name string) *iamv1alpha1.User {
	return &iamv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}
}

func newGroup(name, namespace string) *iamv1alpha1.Group {
	return &iamv1alpha1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}
}

func newTestValidator(objects ...client.Object) *GroupMembershipValidator {
	builder := fake.NewClientBuilder().
		WithScheme(runtimeScheme).
		WithIndex(&iamv1alpha1.GroupMembership{}, groupMembershipCompositeKey, func(rawObj client.Object) []string {
			gm := rawObj.(*iamv1alpha1.GroupMembership)
			return []string{buildGroupMembershipCompositeKey(gm.Spec.UserRef, gm.Spec.GroupRef)}
		})
	if len(objects) > 0 {
		builder = builder.WithObjects(objects...)
	}
	return &GroupMembershipValidator{
		client: builder.Build(),
	}
}

func TestGroupMembership_Create_Valid(t *testing.T) {
	v := newTestValidator(
		newUser("alice"),
		newGroup("eng", "ns1"),
	)

	membership := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	_, err := v.ValidateCreate(platformContextRequest(), membership)
	require.NoError(t, err)
}

func TestGroupMembership_Create_DuplicateRejected(t *testing.T) {
	existing := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	v := newTestValidator(
		newUser("alice"),
		newGroup("eng", "ns1"),
		existing,
	)

	membership := newGroupMembership("gm-2", "ns1", "alice", "eng", "ns1")
	_, err := v.ValidateCreate(platformContextRequest(), membership)
	require.Error(t, err, "duplicate user/group pair must be rejected")
	assert.Contains(t, err.Error(), "alice")
	assert.Contains(t, err.Error(), "eng")
	assert.Contains(t, strings.ToLower(err.Error()), "already a member")
}

func TestGroupMembership_Create_DuplicateInDifferentGroupAllowed(t *testing.T) {
	existing := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	v := newTestValidator(
		newUser("alice"),
		newGroup("eng", "ns1"),
		newGroup("design", "ns1"),
		existing,
	)

	membership := newGroupMembership("gm-2", "ns1", "alice", "design", "ns1")
	_, err := v.ValidateCreate(platformContextRequest(), membership)
	require.NoError(t, err, "same user in a different group is allowed")
}

func TestGroupMembership_Create_DuplicateDifferentUserAllowed(t *testing.T) {
	existing := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	v := newTestValidator(
		newUser("alice"),
		newUser("bob"),
		newGroup("eng", "ns1"),
		existing,
	)

	membership := newGroupMembership("gm-2", "ns1", "bob", "eng", "ns1")
	_, err := v.ValidateCreate(platformContextRequest(), membership)
	require.NoError(t, err, "a different user in the same group is allowed")
}

func TestGroupMembership_Create_DuplicateDifferentNamespaceAllowed(t *testing.T) {
	existing := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	v := newTestValidator(
		newUser("alice"),
		newGroup("eng", "ns1"),
		newGroup("eng", "ns2"),
		existing,
	)

	membership := newGroupMembership("gm-2", "ns2", "alice", "eng", "ns2")
	_, err := v.ValidateCreate(platformContextRequest(), membership)
	require.NoError(t, err, "memberships in different namespaces are independent")
}

func TestGroupMembership_Create_UserDoesNotExistRejected(t *testing.T) {
	v := newTestValidator(
		newGroup("eng", "ns1"),
	)

	membership := newGroupMembership("gm-1", "ns1", "ghost", "eng", "ns1")
	_, err := v.ValidateCreate(platformContextRequest(), membership)
	require.Error(t, err, "a create referencing a missing user must be rejected")
	assert.Contains(t, err.Error(), `"ghost"`)
}

func TestGroupMembership_Create_GroupDoesNotExistRejected(t *testing.T) {
	v := newTestValidator(
		newUser("alice"),
	)

	membership := newGroupMembership("gm-1", "ns1", "alice", "ghost-group", "ns1")
	_, err := v.ValidateCreate(platformContextRequest(), membership)
	require.Error(t, err, "a create referencing a missing group must be rejected")
	assert.Contains(t, err.Error(), `"ghost-group"`)
}

func TestGroupMembership_Update_MetadataOnlyAllowed(t *testing.T) {
	oldMembership := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	newMembership := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	newMembership.Finalizers = []string{"iam.miloapis.com/openfga"}
	newMembership.Labels = map[string]string{"iam.miloapis.com/group-name": "eng"}
	v := newTestValidator()

	_, err := v.ValidateUpdate(context.Background(), oldMembership, newMembership)
	require.NoError(t, err, "metadata-only updates such as the OpenFGA controller adding its finalizer must be allowed")
}

func TestGroupMembership_Update_ChangeGroupRejected(t *testing.T) {
	oldMembership := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	updated := newGroupMembership("gm-1", "ns1", "alice", "design", "ns1")
	v := newTestValidator()

	_, err := v.ValidateUpdate(context.Background(), oldMembership, updated)
	require.Error(t, err, "changing the group pointer must be rejected")
	assert.Contains(t, err.Error(), "immutable")
}

func TestGroupMembership_Update_ChangeUserRejected(t *testing.T) {
	oldMembership := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	updated := newGroupMembership("gm-1", "ns1", "bob", "eng", "ns1")
	v := newTestValidator()

	_, err := v.ValidateUpdate(context.Background(), oldMembership, updated)
	require.Error(t, err, "changing the user pointer must be rejected")
	assert.Contains(t, err.Error(), "immutable")
}

func TestGroupMembership_Update_ChangeGroupNamespaceRejected(t *testing.T) {
	oldMembership := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	updated := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns2")
	v := newTestValidator()

	_, err := v.ValidateUpdate(context.Background(), oldMembership, updated)
	require.Error(t, err, "changing the referenced group namespace must be rejected")
	assert.Contains(t, err.Error(), "immutable")
}

func TestGroupMembership_Delete_Allowed(t *testing.T) {
	membership := newGroupMembership("gm-1", "ns1", "alice", "eng", "ns1")
	v := newTestValidator()

	_, err := v.ValidateDelete(context.Background(), membership)
	require.NoError(t, err, "deletion must be allowed")
}

func TestGroupMembership_Create_OrgScope(t *testing.T) {
	orgNS := resourcemanagerv1alpha1.OrganizationNamespace("acme")
	otherNS := resourcemanagerv1alpha1.OrganizationNamespace("other")

	newValidator := func() *GroupMembershipValidator {
		return newTestValidator(
			newUser("alice"),
			newUser("mallory"),
			newGroup("eng", orgNS),
			newGroup("eng", otherNS),
			newGroup("staff-users", "milo-system"),
			testMembership("acme", "alice"),
			testMembership("other", "mallory"),
		)
	}

	tests := map[string]struct {
		membership *iamv1alpha1.GroupMembership
		contains   []string
	}{
		"member joins a group in the organization": {
			membership: newGroupMembership("gm-1", orgNS, "alice", "eng", orgNS),
		},
		"platform staff group is rejected": {
			membership: newGroupMembership("gm-1", orgNS, "alice", "staff-users", "milo-system"),
			contains:   []string{"spec.groupRef.namespace", `"milo-system"`},
		},
		"another organization's group is rejected": {
			membership: newGroupMembership("gm-1", orgNS, "alice", "eng", otherNS),
			contains:   []string{"spec.groupRef.namespace", otherNS},
		},
		"user outside the organization is rejected": {
			membership: newGroupMembership("gm-1", orgNS, "mallory", "eng", orgNS),
			contains:   []string{"spec.userRef.name", `"mallory"`, "not a member of the organization"},
		},
		"both checks are reported together": {
			membership: newGroupMembership("gm-1", orgNS, "mallory", "staff-users", "milo-system"),
			contains:   []string{"spec.groupRef.namespace", "spec.userRef.name"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := newValidator().ValidateCreate(orgContextRequest("acme"), tc.membership)
			if len(tc.contains) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tc.contains {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestGroupMembership_Create_PlatformScopeAllowsCrossNamespace(t *testing.T) {
	// Platform operators manage platform groups such as staff-users outside
	// any organization, so the organization-scope checks do not apply.
	v := newTestValidator(
		newUser("alice"),
		newGroup("staff-users", "milo-system"),
	)

	membership := newGroupMembership("gm-1", "milo-system", "alice", "staff-users", "milo-system")
	_, err := v.ValidateCreate(platformContextRequest(), membership)
	require.NoError(t, err)
}

func TestGroupMembership_Create_ProjectScopeRejected(t *testing.T) {
	v := newTestValidator(
		newUser("alice"),
		newGroup("eng", "default"),
	)

	membership := newGroupMembership("gm-1", "default", "alice", "eng", "default")
	_, err := v.ValidateCreate(projectContextRequest("web"), membership)
	require.Error(t, err, "project-context group memberships must fail closed")
	assert.True(t, apierrors.IsForbidden(err), "expected a Forbidden error, got %v", err)
	assert.Contains(t, err.Error(), `project "web"`)
}
