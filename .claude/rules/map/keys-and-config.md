---
paths:
  - "internal/service/kms/**"
  - "internal/service/secretsmanager/**"
  - "internal/service/ssm/**"
  - "internal/service/sts/**"
verified-at: b62dabcfd916abd81c2d2ce8b9aded930e437d99
---
# KMS, Secrets Manager, SSM and STS
KMS keys and crypto, Secrets Manager secrets, the SSM Parameter Store, and STS credentials.
- Entry points: `kms/doc.go`, `kms/key.go`, `kms/resolve.go`, `kms/snapshot.go`; `secretsmanager/state.go`, `secretsmanager/value-ops.go`; `ssm/state.go`, `ssm/secret-reference.go`; `sts/sts.go`, `sts/operations.go`.
- How it works:
  - **KMS:**
    - Keys, aliases and grants are kept per account and region. `resolve.go` accepts a key id, a key ARN, an alias name or an alias ARN.
    - Symmetric ciphertext format: `kms/ciphertext/`. Key material: `key-spec.go`, `asymmetric.go`, `secp256k1.go`, `mac.go`.
    - Imported material: `import.go` and `keywrap.go` (RFC 3394/5649). Rotation: `rotation.go`.
    - Reserved aliases such as `alias/aws/s3` create their key on first use.
  - **Secrets Manager:**
    - Staging labels (AWSCURRENT, AWSPREVIOUS) move in `version-ops.go`.
    - Replicas: `replication.go`. Lambda rotation: `rotation.go`. Generated passwords: `password.go`.
  - **SSM:**
    - Only the Parameter Store and maintenance-window records are built; the rest is 501.
    - A name under `/aws/reference/secretsmanager/` resolves by in-process GetSecretValue (`secret-reference.go`). SSM imports no Secrets Manager package.
    - A SecureString is stored as `kms:<keyid>:<value>`, and nothing calls KMS.
  - **STS:** issues access keys that carry the account (`credentials.go`). Sessions live per account in region `global` (`sessions.go`). Answers in XML, or JSON through `json-accept.go`. AssumeRole reads the RoleId by in-process IAM GetRole (`role-id.go`).
  - **Persistence:** KMS, Secrets Manager and SSM each have a `snapshot.go` with a `{"v":1}` envelope. STS persists nothing.
- Touches: `internal/inproc` (SSM to Secrets Manager, STS to IAM); DynamoDB and S3 call KMS; state; `internal/protocol/awsjson`; `internal/protocol/query` (STS).
- Watch out:
  - The KMS snapshot holds key material in plaintext. It is written mode 0600.
  - No KMS timer is restored: nothing acts on DeletionDate or NextRotationDate.
  - Grants live in the caller's account and region, not the key's, and are not enforced.
  - Some KMS reads write (reserved aliases).
  - The STS session sweep is lazy; a one-region reset keeps the `global` sessions.
  - `ssm` splitSelector tells an ARN from a name by counting colons.
