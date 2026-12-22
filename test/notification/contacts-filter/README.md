# Test: `contacts-filter`

End-to-end tests for Contact filtering.

This test verifies:
- User can only see their own contacts when listing
- User cannot see contacts belonging to other users
- Manual field selectors are overridden to enforce user scope


## Steps

| # | Name | Bindings | Try | Catch | Finally | Cleanup |
|:-:|---|:-:|:-:|:-:|:-:|:-:|
| 1 | [setup-users](#step-setup-users) | 0 | 3 | 0 | 0 | 0 |
| 2 | [setup-other-user-contact](#step-setup-other-user-contact) | 0 | 2 | 0 | 0 | 0 |
| 3 | [setup-test-user-contact](#step-setup-test-user-contact) | 0 | 2 | 0 | 0 | 0 |
| 4 | [verify-filter-only-shows-test-user-contact](#step-verify-filter-only-shows-test-user-contact) | 0 | 1 | 0 | 0 | 0 |
| 5 | [verify-field-selector-override](#step-verify-field-selector-override) | 0 | 1 | 0 | 0 | 0 |

### Step: `setup-users`

Create the two users of this suite

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `wait` | 0 | 0 | *No description* |
| 3 | `wait` | 0 | 0 | *No description* |

### Step: `setup-other-user-contact`

Create the contact for the other user

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |

### Step: `setup-test-user-contact`

Create the contact for contacts-filter-user

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `apply` | 0 | 0 | *No description* |
| 2 | `assert` | 0 | 0 | *No description* |

### Step: `verify-filter-only-shows-test-user-contact`

Verify that contacts-filter-user can only see their own contact

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |

### Step: `verify-field-selector-override`

Verify that attempting to spy on other users is blocked by filter override

#### Try

| # | Operation | Bindings | Outputs | Description |
|:-:|---|:-:|:-:|---|
| 1 | `script` | 0 | 0 | *No description* |

---

