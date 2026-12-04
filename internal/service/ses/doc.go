// Package ses implements Amazon SES v1 (the 2010-12-01 query API): identities
// and their verification, templates, configuration sets with SNS event
// destinations, receipt rule sets, the sending quota and statistics, and the
// four send operations. It follows moto's SES backend as LocalStack's provider
// patches it, since LocalStack serves SES from moto.
//
// No mail leaves the process. Every message SendEmail, SendTemplatedEmail and
// SendRawEmail accept is kept in one mailbox for the whole process, as
// LocalStack's EMAILS dict is, and served at /_gostack/services/ses/messages
// and LocalStack's /_aws/ses (developer-mailbox.go). SNS delivers its email and
// email-json subscriptions into the same mailbox, through SendEmail.
//
// A configuration set's SNS event destinations get the Send and Delivery
// events of a send, published to the topic through the gateway as the topic's
// owner (events.go). The publish runs with no SES lock held: SNS delivering to
// an email subscription calls back into SES.
package ses
