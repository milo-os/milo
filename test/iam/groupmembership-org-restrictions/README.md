# Test: `groupmembership-org-restrictions`

Tests the GroupMembership validating webhook's parent-context restrictions.

The authorizer checks only the request namespace, not the references inside
the object. A GroupMembership created in the organization's namespace could
otherwise point spec.groupRef at a group in another organization or in a
platform namespace (such as the staff-users group in milo-system), and the
OpenFGA controller would then add the user to that group.

In an organization context the webhook enforces:

- spec.groupRef must name a group in the organization's namespace.
- spec.userRef must name a member of the organization.

In a project context the webhook rejects every create, because
project-scoped memberships are not supported yet.

In the platform context (no parent) neither rule applies, so platform
operators can still manage platform groups.

This test verifies:
- A member joining a group in the organization is accepted.
- A group in another organization is denied.
- A group in a platform namespace is denied.
- A user who is not a member of the organization is denied.
- A request that breaks both rules reports both errors.
- A cross-namespace membership created in the platform context is accepted.
- A membership created through a project control plane is denied.

The organization and project steps run as test-user (system:authenticated),
who is granted RBAC to create GroupMemberships by the setup, mirroring an
organization owner. They cannot run as the admin user: the webhook treats
system:masters as having no parent context (matching the policybinding,
organization, and user webhooks), so a superuser would see every denied
membership allowed.


## Steps

| # | Name | Bindings | Try | Catch | Finally | Cleanup |
|:-:|---|:-:|:-:|:-:|:-:|:-:|
| 1 | [setup-organizations](#step-setup-organizations) | 0 | 4 | 0 | 0 | 0 |
| 2 | [setup-platform-namespace](#step-setup-platform-namespace) | 0 | 1 | 0 | 0 | 0 |
| 3 | [setup-users](#step-setup-users) | 0 | 3 | 0 | 0 | 0 |
| 4 | [setup-groups](#step-setup-groups) | 0 | 1 | 0 | 0 | 0 |
| 5 | [grant-groupmembership-rbac](#step-grant-groupmembership-rbac) | 0 | 1 | 0 | 0 | 0 |
| 6 | [allow-member-in-org-group](#step-allow-member-in-org-group) | 0 | 2 | 0 | 0 | 0 |
| 7 | [deny-group-in-another-organization](#step-deny-group-in-another-organization) | 0 | 1 | 0 | 0 | 0 |
| 8 | [deny-group-in-platform-namespace](#step-deny-group-in-platform-namespace) | 0 | 1 | 0 | 0 | 0 |
| 9 | [deny-user-outside-organization](#step-deny-user-outside-organization) | 0 | 1 | 0 | 0 | 0 |
| 10 | [deny-both-rules-reported](#step-deny-both-rules-reported) | 0 | 1 | 0 | 0 | 0 |
| 11 | [allow-cross-namespace-in-platform-context](#step-allow-cross-namespace-in-platform-context) | 0 | 2 | 0 | 0 | 0 |
| 12 | [create-project-a](#step-create-project-a) | 0 | 2 | 0 | 0 | 0 |
| 13 | [grant-project-groupmembership-rbac](#step-grant-project-groupmembership-rbac) | 0 | 1 | 0 | 0 | 0 |
| 14 | [deny-project-context](#step-deny-project-context) | 0 | 1 | 0 | 0 | 0 |

### Step: `setup-organizations`

Create the two test organizations and wait for their namespaces

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `apply` | 0 | 0 | *No description* |
| 3 | `wait` | 0 | 0 | *No description* |
| 4 | `wait` | 0 | 0 | *No description* |

### Step: `setup-platform-namespace`

Create a platform namespace that belongs to no organization

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |

### Step: `setup-users`

Create a member of Organization A and a user outside it

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `wait` | 0 | 0 | *No description* |
| 3 | `apply` | 0 | 0 | *No description* |

### Step: `setup-groups`

Create a group in each organization and one in the platform namespace

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |

### Step: `grant-groupmembership-rbac`

Authorize test-user to create GroupMemberships in Organization A's namespace

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |

### Step: `allow-member-in-org-group`

A member of the organization joining a group in the organization is accepted

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `create` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |

### Step: `deny-group-in-another-organization`

A group in another organization's namespace is denied

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `create` | 0 | 0 | *No description* |

### Step: `deny-group-in-platform-namespace`

A group in a platform namespace, such as the staff group, is denied

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `create` | 0 | 0 | *No description* |

### Step: `deny-user-outside-organization`

A user who is not a member of the organization is denied

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `create` | 0 | 0 | *No description* |

### Step: `deny-both-rules-reported`

A membership that breaks both rules reports both errors

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `create` | 0 | 0 | *No description* |

### Step: `allow-cross-namespace-in-platform-context`

Platform operators can still add any user to a platform group

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `create` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |

### Step: `create-project-a`

Create a Project in Organization A and wait for its control plane

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `wait` | 0 | 0 | *No description* |

### Step: `grant-project-groupmembership-rbac`

Authorize test-user to create GroupMemberships through a project control plane

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |

### Step: `deny-project-context`

A GroupMembership created through a project control plane is denied

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |

---

