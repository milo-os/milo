# Test: `agreements`

End-to-end test for the agreements API (agreements.miloapis.com) and the
TermsAccepted condition, with the Agreements feature gate on in the
controller manager.

Staff publish a document and its first revision in the platform context.
test-user (token test-user-token, UID test-user) reads them and accepts in
its own user context, through RBAC granted here, because this
environment has no authorization provider.

Covers:
  - TermsAccepted on test-user turning False when a required document is
    published, True once test-user accepts, and False again when a new
    revision takes effect;
  - reading the document and its revision in the user context;
  - refusing a duplicate acceptance, an outdated revision, an acceptance
    for another user, a wrong name, a wrong content hash, and a document
    that sets appliesTo;
  - refusing a misnamed revision, generateName, a version that isn't
    v<major>.<minor>.<patch>, a second publish of one version, and a
    revision delete;
  - TermsAccepted on organizations: False once a document lists
    Organization, True once an owner accepts, with a member who isn't an
    owner and a user who isn't a member refused, and a platform-context
    caller exempt from the owner check;
  - TermsAccepted leaving the other conditions of users and organizations
    in place.

Revisions and acceptances can never be deleted, so the test deletes
nothing (skipDelete). CI runs this suite alone, in the agreements
environment of test-environment-validation, on a KinD cluster it tears
down afterwards. Don't run it against a cluster you keep.


## Steps

| # | Name | Bindings | Try | Catch | Finally | Cleanup |
|:-:|---|:-:|:-:|:-:|:-:|:-:|
| 1 | [setup](#step-setup) | 0 | 2 | 0 | 0 | 0 |
| 2 | [publish](#step-publish) | 0 | 4 | 0 | 0 | 0 |
| 3 | [refuse-bad-revisions](#step-refuse-bad-revisions) | 0 | 1 | 0 | 0 | 0 |
| 4 | [terms-pending](#step-terms-pending) | 0 | 1 | 0 | 0 | 0 |
| 5 | [read-from-user-context](#step-read-from-user-context) | 0 | 1 | 0 | 0 | 0 |
| 6 | [refuse-bad-acceptances](#step-refuse-bad-acceptances) | 0 | 2 | 0 | 0 | 0 |
| 7 | [accept](#step-accept) | 0 | 2 | 0 | 0 | 0 |
| 8 | [refuse-applies-to](#step-refuse-applies-to) | 0 | 1 | 0 | 0 | 0 |
| 9 | [new-revision](#step-new-revision) | 0 | 3 | 0 | 0 | 0 |
| 10 | [refuse-outdated-revision](#step-refuse-outdated-revision) | 0 | 1 | 0 | 0 | 0 |
| 11 | [organization-terms-pending](#step-organization-terms-pending) | 0 | 8 | 0 | 0 | 0 |
| 12 | [accept-for-organization](#step-accept-for-organization) | 0 | 4 | 0 | 0 | 0 |

### Step: `setup`

A second user, three organizations, the owner role, and RBAC letting test-user read documents and create acceptances.

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `script` | 0 | 0 | *No description* |

### Step: `publish`

Staff publish a required document and its first revision in the platform context.

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `apply` | 0 | 0 | *No description* |
| 3 | `assert` | 0 | 0 | *No description* |
| 4 | `assert` | 0 | 0 | *No description* |

### Step: `refuse-bad-revisions`

The CRD and the webhooks refuse a misnamed revision, generateName, a
malformed version, a second publish of one version, and a delete.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |

### Step: `terms-pending`

test-user owes the new document, so TermsAccepted is False.

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `assert` | 0 | 0 | *No description* |

### Step: `read-from-user-context`

test-user reads the document and its revision in its own user context.

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |

### Step: `refuse-bad-acceptances`

The webhooks, the CRD, and the owner rule refuse a wrong name, a wrong
content hash, and an acceptance for another user.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |
| 2 | `script` | 0 | 0 | *No description* |

### Step: `accept`

test-user accepts the current revision; the server fills in the accepter, the hash, and the time.

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |

### Step: `refuse-applies-to`

A document limited to some customers through appliesTo is refused.

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |

### Step: `new-revision`

A second revision takes effect, so test-user's TermsAccepted turns False again.

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |
| 3 | `assert` | 0 | 0 | *No description* |

### Step: `refuse-outdated-revision`

The second user can't accept the first revision now that the second is in effect.

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |

### Step: `organization-terms-pending`

Staff publish a document that lists Organization, so every
organization owes it. A condition another writer set on the
organization stays in place.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |
| 3 | `script` | 0 | 0 | *No description* |
| 4 | `apply` | 0 | 0 | *No description* |
| 5 | `apply` | 0 | 0 | *No description* |
| 6 | `assert` | 0 | 0 | *No description* |
| 7 | `assert` | 0 | 0 | *No description* |
| 8 | `assert` | 0 | 0 | *No description* |

### Step: `accept-for-organization`

In its own user context, test-user accepts for the organization it
owns, and is refused for one it only belongs to and one it doesn't
belong to. A platform-context caller then records the acceptance the
last refusal blocked.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |
| 3 | `assert` | 0 | 0 | *No description* |
| 4 | `assert` | 0 | 0 | *No description* |

---

