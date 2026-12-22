# Contacts That Name a User With a Different Address

**Severity:** Data cleanup · **Alert:** none

## What This Is

A `Contact` can name a `User` in `spec.subject`. Its `spec.email` must then be
that User's address. Milo refuses a Contact that breaks this rule, but older
Contacts from before the check can still exist. This runbook lists and repairs
them.

Letter case and surrounding spaces do not count as a difference.

## Impact

Milo does not treat such a Contact as the User's own. It gives the User another
Contact and leaves this one as it is.

- Email sent to the Contact reaches an address that is not the User's.
- Milo never deletes or changes the address of a Contact because of the
  mismatch.
- **Milo deletes every Contact that names a User when that User's platform
  access is rejected.** That includes a Contact that belongs to someone else.
  Deleting the User can also delete the Contact, which has the User as its
  owner.

The User's own Contact can differ for a moment after the User's address
changes. Milo then moves it to the new address. It counts a Contact as the
User's own when the Contact's `UserSynced` condition is `True`, or when the
Contact has no such condition and is named `user-<user ID>` in the namespace
where Milo creates Contacts (`milo-system` by default).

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
  def norm: gsub("^\\s+|\\s+$";"")|ascii_downcase;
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
