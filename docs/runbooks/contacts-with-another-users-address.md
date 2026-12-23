# Contacts That Name a User With a Different Address

**Severity:** Data cleanup · **Alert:** none

## What This Is

A `Contact` can name a `User` in `spec.subject`. Its `spec.email` must then be
that User's address. Milo refuses a Contact that breaks this rule, but older
Contacts from before the check can still exist. This runbook lists and repairs
them.

The case of the letters A to Z and surrounding whitespace do not count as a
difference.

## Impact

What Milo does depends on whether it counts the Contact as the User's own. It
does when one of these is true:

- The Contact's `UserSynced` condition is `True`: Milo linked it to the User.
- The Contact has no `UserSynced` condition and is named `user-<user ID>` in
  the namespace where Milo creates Contacts (`milo-system` by default).

**The User's own Contact.** When the User's platform access is Approved, the
User's address is verified, and no other Contact that names the User has that
address, Milo **replaces the Contact's address with the User's** at the next
sync. It also deletes any Contact that has the User's address and names nobody.
The first sync comes right after an upgrade. When another Contact that names
the User has the User's address, Milo uses that one and sets `UserSynced` to
`False` on this one. When several count as the User's own and none has the
address, Milo keeps one and sets `UserSynced` to `False` on the rest. The
replacement fails, and Milo retries it, while a Contact that names another User
has the address.

**Any other Contact.** Milo leaves its address, names, and subject as they are.
An approved User with a verified address gets another Contact, and email sent
to this one reaches an address that is not the User's.

**While the User is not approved, or `status.emailVerification` is not
`Verified`,** Milo changes no Contact's address, names, or subject, and creates
none. It only sets `UserSynced`, when one of the Contacts that name the User
has the User's address.

Milo never deletes a Contact because of the mismatch, but a listed Contact can
still disappear:

- **Milo deletes every Contact that names a User when that User's platform
  access is rejected.** That includes a Contact that belongs to someone else.
- Deleting the User can also delete the Contact, which has the User as its
  owner.

### Before an upgrade

Run the list below before you upgrade to the first version with this check. If
the address of a listed Contact must be kept, note it, delete the Contact, and
create one with that address, another name, and no `spec.subject`. After the
upgrade the address may already be replaced. See [Resolution](#resolution) for
what deleting a Contact removes.

## Investigation

> **Warning:** Both files below hold the address of every person on the
> platform. Keep them on your own machine, do not share or commit them, and
> delete them as soon as you finish.

### 1. Save the Users and Contacts

Run every step in the same shell, against the Milo core control plane. The
directory that `mktemp` creates is readable only by you.

```sh
dir=$(mktemp -d)
kubectl get users.iam.miloapis.com -o json > "$dir/users.json"
kubectl get contacts.notification.miloapis.com -A -o json > "$dir/contacts.json"
```

### 2. List the mismatches

```sh
jq -rn --slurpfile u "$dir/users.json" --slurpfile c "$dir/contacts.json" '
  def norm: gsub("^[ \t\n\u000b\f\r]+|[ \t\n\u000b\f\r]+$";"")|ascii_downcase;
  ($u[0].items|map({(.metadata.name):(.spec.email|norm)})|add) as $m
  | $c[0].items[]
  | select(.spec.subject.kind=="User" and $m[.spec.subject.name]!=(.spec.email|norm))
  | [.metadata.namespace,.metadata.uid,.spec.subject.name]
  | @tsv'
```

Each line has the Contact's namespace, the Contact's UID, and the User's ID.
The list leaves out Contact names, because the name of a newsletter Contact
contains part of the address. No output means no mismatches.

A Contact whose User does not exist is listed too. Milo removes the User from
such a Contact by itself, so run both steps again before you act on it. If the
list names every Contact, check that `users.json` is complete.

### 3. Look at one Contact

```sh
jq --arg uid '<contact-uid>' '.items[] | select(.metadata.uid==$uid)' "$dir/contacts.json"
```

Decide whose address it is before you change anything.

## Resolution

**The Contact is the User's, with a wrong or old address:** set the User's
current address.

```sh
kubectl patch contacts.notification.miloapis.com <contact-name> -n <namespace> \
  --type merge -p '{"spec":{"email":"<address-of-the-user>"}}'
```

Milo refuses this with `already has this email` when another Contact has the
address, usually the one it created for the User. The User then needs no
repair, and you can delete the mismatched Contact.

**The Contact belongs to someone else, or the User has another Contact:**
delete it.

```sh
kubectl delete contacts.notification.miloapis.com <contact-name> -n <namespace>
```

Deleting a Contact also removes what hangs on it: the notes about it in the
same namespace, and its entry at the email provider with the subscriptions held
there. Memberships and opt-outs that refer to it no longer apply. If the person
still wants email, they must sign up again. Check for opt-outs first, so that
nobody who opted out is signed up again:

```sh
kubectl get contactgroupmembershipremovals.notification.miloapis.com -n <namespace> -o json \
  | jq -r --arg name '<contact-name>' '.items[] | select(.spec.contactRef.name==$name) | .spec.contactGroupRef.name'
```

Repeat steps 1 and 2 to confirm that the list is empty.

## Clean Up

Delete both files right away:

```sh
rm -rf -- "$dir"
```
