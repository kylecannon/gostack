# Security

## Reporting a vulnerability

Report it through GitHub's private vulnerability reporting: on the repository
page, open the Security tab and choose "Report a vulnerability". Do not open a
public issue for it.

gostack is a pre-alpha project with one maintainer. Expect an acknowledgement,
not a service level. Only the latest published version is supported.

## Trust model

gostack is a local development and test emulator. It is built for a trusted
network, not for exposure.

- It has no authentication and no authorization. It accepts any access key and
  any signature, as LocalStack Community does. IAM policies are stored and never
  enforced. Anyone who can reach port 4566 can read and change everything in it.
- It is not a boundary between accounts. The account and region a call lands in
  come from the access key and the request, and nothing checks the caller owns
  them.
- Its TLS certificate is self-signed unless `CUSTOM_SSL_CERT_PATH` names one.
- `/_gostack/*` and `/_localstack/*` can reset, save and load state, change
  settings (when `ENABLE_CONFIG_UPDATES=1`) and restart the process, with no
  login.
- SNS deliveries to HTTP and HTTPS endpoints go to whatever URL a subscriber
  gives, a private address included.

So: publish the port on `127.0.0.1` only (`127.0.0.1:4566:4566`), or put it on a
private network that holds nothing you would not hand to every other service on
it. Never expose it to the internet or a shared network, and never put real
secrets or personal data in it.

## What counts as a vulnerability

A report is in scope when gostack does something its documentation says it does
not: it reads or writes outside its data folder, runs code from a request, lets a
request crash or exhaust the process within the limits documented in
`docs/compat.md`, or breaks a promise in `docs/migrating.md`. The absence of
authentication is a documented property, not a vulnerability.
