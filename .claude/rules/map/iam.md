---
paths:
  - "internal/service/iam/**"
verified-at: 8d70e41abb08abd41e7c64539b4292cc89fff5c5
---
# IAM
Roles, their inline and attached policies, customer managed policies with versions, and tags. Stored and returned, never enforced.
- Entry points: `iam/provider.go` (`Registration`, `callOf`, `page`), `state.go`, `roles.go`, `role-policies.go`, `policies.go`, `tags.go`, `documents.go`, `snapshot.go`.
- How it works:
  - One `State` per account, kept in the bundle under region `global`, as STS keeps its sessions. An ARN's partition comes from the region of the call that made it.
  - The 26 operations are the ones LocalStack's Lambda and Step Functions tests and fixtures call; the other 150 answer 501 through the generated `Unimplemented`. Users, groups, access keys and instance profiles are among them.
  - Documents are kept as sent and returned URL-encoded (`encodeDocument`, Python's quote), which boto3 decodes. Trust policies must be json, permission policies a json object; nothing more is checked.
  - An AWS managed policy ARN (`arn:aws:iam::aws:policy/...`) attaches by ARN alone; `GetPolicy` on one is NoSuchEntity.
  - Lists page by an integer Marker; empty lists are non-nil so the query codec writes an empty element.
  - `snapshot.go`: `{"v":1}` envelope, accounts sorted, checked whole before Restore replaces anything.
- Touches: wire (`internal/api/iam`, query protocol); state (`store.Bundle`, persist engine as `PERSIST_IAM`).
- Watch out:
  - `Reset` of a single region leaves IAM's `global` state in place.
  - `DeletePolicy` does not check attachments, and a role keeps its attachment to a deleted policy until it detaches it; fixture teardown depends on that order.
  - `DeleteRole` refuses a role that still has inline or attached policies.
