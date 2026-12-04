package ses

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// The developer endpoints of the mailbox, LocalStack's SesServiceApiResource.
// The gateway scopes Registration.DeveloperMount to /_gostack/services/ses and
// /_aws/ses, so the paths here are relative to those: "/" is LocalStack's
// /_aws/ses, and "/messages" is /_gostack/services/ses/messages. Both answer
// under both prefixes.
const (
	mailboxRoot     = "/"
	mailboxMessages = "/messages"

	// mailboxSizeHint is the room a listing starts with.
	mailboxSizeHint = 4 << 10
)

// mountDeveloperAPI adds the mailbox routes. It is the DeveloperMount of the
// registration.
func (p *Provider) mountDeveloperAPI(r chi.Router) {
	for _, path := range []string{mailboxRoot, mailboxMessages} {
		r.Get(path, p.listMail)
		r.Delete(path, p.deleteMail)
	}
}

// listMail answers {"messages":[...]}, the kept messages in the order they were
// sent, narrowed by the id and email (the Source) parameters.
func (p *Provider) listMail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	body := p.mailbox.list(make([]byte, 0, mailboxSizeHint), q.Get("id"), q.Get("email"))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	// An error is a write to a client that is gone, and there is no one left
	// to tell.
	_, err := w.Write(body)
	if err != nil {
		return
	}
}

// deleteMail drops the message the id parameter names, or every message when
// there is no id, and answers 204. An id that names no message is a 204 too,
// where LocalStack fails with a 500.
func (p *Provider) deleteMail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Has("id") {
		p.mailbox.remove(q.Get("id"))
	} else {
		p.mailbox.clear()
	}
	w.WriteHeader(http.StatusNoContent)
}
