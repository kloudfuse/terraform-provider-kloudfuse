---
page_title: "Users, teams, roles and policies"
subcategory: ""
description: |-
  How Kloudfuse access works, and which resource manages each part.
---

# Users, teams, roles and policies

Kloudfuse access has two independent parts:

| | Role | Policy |
|---|---|---|
| Answers | What can this identity **do**? | What **data** can it **see**? |
| Values | `Viewer`, `Editor`, `Admin` | Streams plus label filters, e.g. logs and metrics where `service = payments` |
| Set on | A user (`kloudfuse_user.role`) or service account (`kloudfuse_service_account.role`) | Assigned to users, teams and service accounts (`policies = [...]`) |
| Combining | One role per identity | A user's access combines their own policies with their teams' |

Writing through the Kloudfuse API, including with this provider, needs the `Admin` role.

## Which resource to use

| To manage | Use |
|---|---|
| A data-access rule | `kloudfuse_policy` |
| A group of users and the policies they share | `kloudfuse_team` (`members`, `policies`) |
| A person's name, role and own policies | `kloudfuse_user` |
| An automation identity and its API tokens | `kloudfuse_service_account`, `kloudfuse_service_account_token` |
| Query priority and timeouts | `kloudfuse_query_priority`, `kloudfuse_query_class_defaults` |

## Users and first sign-in

Kloudfuse creates a user when they first sign in. The provider never creates users, but you can declare
them in advance:

* **Policies** on `kloudfuse_user` are assigned immediately, by email, and take effect at the user's first
  sign-in.
* **Name and role** need the user to exist. They are applied by the first `terraform apply` after the
  user's first sign-in; until then `exists = false` and each apply prints a warning.
* **Team membership** (`kloudfuse_team.members`) also needs the user to exist; adding someone who hasn't
  signed in yet fails with a clear error. Give new hires access through `kloudfuse_user.policies` or through
  a team that SSO group sync adds them to.

## With single sign-on

* If your identity provider assigns roles, **leave `role` unset** on `kloudfuse_user`: Kloudfuse resets the
  role from the identity provider at every sign-in.
* If SSO group sync manages team membership, **leave `members` unset** on `kloudfuse_team` and manage only
  its `policies`.
* Leaving an attribute unset means Terraform reads it but never changes it.
