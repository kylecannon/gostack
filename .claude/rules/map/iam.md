---
paths:
  - "internal/service/iam/**"
verified-at: a03b8b3f12ebd09d631256e5107231fe929a11ba
---
# IAM
Roles, their inline and attached policies, customer managed policies with versions, tags, and users with access keys. Stored and returned, never enforced.
- Entry points: `iam/provider.go` (`Registration`, `callOf`, `page`), `state.go`, `roles.go`, `role-policies.go`, `policies.go`, `tags.go`, `users.go`, `documents.go`, `constraints.go`, `policy-document.go`, `snapshot.go`.
- How it works:
  - One `State` per account, kept in the bundle under region `global`, as STS keeps its sessions. An ARN's partition comes from the region of the call that made it.
  - 26 operations are the ones LocalStack's Lambda and Step Functions tests and fixtures call; CreateUser, DeleteUser, CreateAccessKey, ListAccessKeys and DeleteAccessKey serve STS's tests. The other 145 answer 501 through the generated `Unimplemented`.
  - `users.go`: access keys carry their account like STS's (`account.NewAccessKeyID`, LKIA, or AKIA under parity). `SecretOf` and `UserOfAccessKey` are wired in `cmd/gostack/services.go` into S3's presign check and STS GetCallerIdentity.
  - `constraints.go` checks names, paths and bounded members against the botocore shapes before `callOf`.
  - Documents are kept as sent and returned URL-encoded (`encodeDocument`, Python's quote), which boto3 decodes. Trust policies must be json; permission policies go through `policy-document.go`, a port of moto's validator.
  - An AWS managed policy ARN (`arn:aws:iam::aws:policy/...`) attaches by ARN alone; `GetPolicy` on one is NoSuchEntity.
  - Lists page by an integer Marker; empty lists are non-nil so the query codec writes an empty element.
  - `snapshot.go`: `{"v":1}` envelope, accounts sorted, checked whole before Restore puts anything in place; an invalid one leaves IAM empty.
- Touches: wire (`internal/api/iam`, query protocol); state (`store.Bundle`, persist engine as `PERSIST_IAM`).
- Watch out:
  - `Reset` of a single region leaves IAM's `global` state in place.
  - `DeletePolicy` does not check attachments, and a role keeps its attachment to a deleted policy until it detaches it; fixture teardown depends on that order.
  - `DeleteRole` refuses a role that still has inline or attached policies; `DeleteUser` one that still has access keys.
  - The snapshot holds access key secrets in plaintext.
