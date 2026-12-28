# Test: `userinvitation-email-domain`

End-to-end tests for email domain offers, which are the UserInvitations Milo
creates for people at an organization's verified email domain. They cover
GitHub issue #1142, where an expired invitation stopped someone from being
offered membership.

This test verifies:
- Someone with no invitation, or only an expired one, is offered membership
- Someone with a live invitation, or who declined one, is not
- Resending an expired invitation replaces the domain offer, and accepting
  it grants the role the inviter chose
- A second direct invitation is still rejected as a duplicate
- Turning email domain joining off deletes pending offers only

The test environment has no network-services-operator, so the test installs a
minimal Domain CRD and creates a Domain that is already Verified. Proving
ownership of a domain is not covered here.

The controller manager must run with the EmailDomainJoining feature gate,
which the test environment turns on.


## Steps

| # | Name | Bindings | Try | Catch | Finally | Cleanup |
|:-:|---|:-:|:-:|:-:|:-:|:-:|
| 1 | [setup-organization-and-users](#step-setup-organization-and-users) | 0 | 7 | 0 | 0 | 0 |
| 2 | [create-project](#step-create-project) | 0 | 2 | 0 | 0 | 0 |
| 3 | [create-verified-domain](#step-create-verified-domain) | 0 | 1 | 0 | 0 | 0 |
| 4 | [create-earlier-invitations](#step-create-earlier-invitations) | 0 | 3 | 0 | 0 | 0 |
| 5 | [turn-on-email-domain-joining](#step-turn-on-email-domain-joining) | 0 | 2 | 0 | 0 | 0 |
| 6 | [offers-reach-only-the-right-people](#step-offers-reach-only-the-right-people) | 0 | 3 | 0 | 0 | 0 |
| 7 | [resent-invitation-replaces-offer](#step-resent-invitation-replaces-offer) | 0 | 6 | 0 | 0 | 0 |
| 8 | [accepting-grants-the-chosen-role](#step-accepting-grants-the-chosen-role) | 0 | 2 | 0 | 0 | 0 |
| 9 | [turning-off-deletes-pending-offers](#step-turning-off-deletes-pending-offers) | 0 | 4 | 0 | 0 | 0 |

### Step: `setup-organization-and-users`

Create the organization and four users at its email domain

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `wait` | 0 | 0 | *No description* |
| 3 | `apply` | 0 | 0 | *No description* |
| 4 | `wait` | 0 | 0 | *No description* |
| 5 | `apply` | 0 | 0 | *No description* |
| 6 | `apply` | 0 | 0 | *No description* |
| 7 | `wait` | 0 | 0 | *No description* |

### Step: `create-project`

Create the project that holds the organization's Domain

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `wait` | 0 | 0 | *No description* |

### Step: `create-verified-domain`

Create a Domain in the project that is already Verified

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |

### Step: `create-earlier-invitations`

Invite three of the users before email domain joining is turned on, leaving
one invitation live, one expired, and one declined and past its expiration
date. The fourth user has no invitation.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `script` | 0 | 0 | Create two invitations that expire shortly, and decline one of them |
| 3 | `wait` | 0 | 0 | *No description* |

### Step: `turn-on-email-domain-joining`

Turn on email domain joining with the viewer role

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |

### Step: `offers-reach-only-the-right-people`

The user with no invitation and the user whose only invitation expired are
offered membership. The users with a live or declined invitation are not.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `assert` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |
| 3 | `script` | 0 | 0 | Nobody else was offered membership, and earlier invitations are kept |

### Step: `resent-invitation-replaces-offer`

Resend the expired invitation the way clients do, by deleting it and
creating a new one. The new invitation is admitted despite the pending
offer, and the offer is deleted.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `delete` | 0 | 0 | *No description* |
| 2 | `apply` | 0 | 0 | *No description* |
| 3 | `error` | 0 | 0 | *No description* |
| 4 | `wait` | 0 | 0 | *No description* |
| 5 | `assert` | 0 | 0 | Another user's offer is not affected |
| 6 | `apply` | 0 | 0 | A second direct invitation is still a duplicate |

### Step: `accepting-grants-the-chosen-role`

Accepting the resent invitation grants the role the inviter chose,
not the viewer role from the domain offer.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |

### Step: `turning-off-deletes-pending-offers`

Turning email domain joining off deletes the remaining pending offer and
leaves direct invitations alone.


#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |
| 2 | `error` | 0 | 0 | *No description* |
| 3 | `assert` | 0 | 0 | *No description* |
| 4 | `assert` | 0 | 0 | *No description* |

---

