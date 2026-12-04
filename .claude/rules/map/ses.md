---
paths:
  - "internal/service/ses/**"
  - "internal/service/sns/email-delivery.go"
verified-at: 9c32018ee24d9b7d2aa1daf3d667be0d37d553da
---
# SES
SES v1 over the query protocol: identities, sends, templates, configuration sets with SNS event destinations, receipt rule sets and filters, identity policies, and the mailbox LocalStack serves at `/_aws/ses`.
- Entry points: `ses/doc.go`, `provider.go` (Registration), `state.go`, `send.go`, `events.go`, `mailbox.go`, `developer-mailbox.go`, `snapshot.go`.
- How it works:
  - **State:** one State per account and region (`store.Bundle`), one lock each. LocalStack's provider over moto: the checks and messages follow `ses/provider.py` and moto's `ses/models.py`.
  - **Sends:** `accept` checks the recipient limit, the verified source, the addresses and the template, counts the recipients and copies the configuration set's destinations under the State lock. Events and the mailbox follow with no lock held.
  - **Mailbox:** one per process, every account and region together, as LocalStack's `EMAILS`. Each message is marshalled once, at the send. GET and DELETE at `/_gostack/services/ses/messages`, `/_gostack/services/ses` and the `/_aws/ses` aliases.
  - **Event destinations:** `Send` and `Delivery` events are published to the destination's topic through an inproc SNS `Publish`, as the topic ARN's account and region. A missing topic or SNS not served drops the event and logs it.
  - **Account and identities:** `identity-policies.go` holds policies, DKIM on/off and the account sending switch (a send answers `AccountSendingPausedException` while it is off); `receipt-filters.go` the IP filters; `ListIdentities` pages by offset token.
  - **Templates:** `render.go` is moto's Handlebars subset (`{{v}}`, `#each`, `#if`/`else`) and the MIME text TestRenderTemplate answers.
  - **Persistence:** `snapshot.go`, `{"v":1}` envelope. The mailbox is not saved.
- Touches: `internal/inproc` (SES to SNS); SNS email and email-json subscriptions call SES `VerifyEmailAddress` and `SendEmail` as the default account in us-east-1 (`sns/email-delivery.go`); the generated `internal/api/ses`; state.
- Watch out:
  - Never publish with a State lock held: an email subscription on the topic calls back into SES.
  - Operations not built answer 501 from `api.Unimplemented`.
