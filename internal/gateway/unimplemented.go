package gateway

import (
	"log/slog"
	"net/http"
	"sync"
)

// maxUnimplementedLogged bounds the services unimplementedLog remembers. A
// service it names can come from the caller's signing name, so the set has to
// stop growing somewhere; past the bound a new name is answered and not logged.
const maxUnimplementedLogged = 256

// unimplementedLog logs the first call to each service gostack does not
// implement, once per gateway. The zero value is ready.
type unimplementedLog struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

// note logs the call r to service when it is the first for that service.
func (l *unimplementedLog) note(r *http.Request, service string) {
	l.mu.Lock()

	_, seen := l.seen[service]
	first := !seen && len(l.seen) < maxUnimplementedLogged

	if first {
		if l.seen == nil {
			l.seen = make(map[string]struct{})
		}

		l.seen[service] = struct{}{}
	}

	l.mu.Unlock()

	if first {
		slog.WarnContext(r.Context(), "gostack does not implement this service; its calls answer 501",
			"service", service)
	}
}
