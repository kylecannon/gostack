package ses

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"sync"
	"time"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

// mailTimeLayout is the Timestamp of a kept message, LocalStack's
// TIMESTAMP_FORMAT: UTC to the second, with no zone.
const mailTimeLayout = "2006-01-02T15:04:05"

// mailbox keeps every message SES accepted, in the order it accepted them, for
// the whole process: LocalStack's EMAILS. Each message is kept as the JSON
// object the developer endpoint answers with, so a listing only joins them.
type mailbox struct {
	mu    sync.RWMutex
	byID  map[string]*sentMail
	order []*sentMail
}

// sentMail is one kept message: its id and Source, the two fields a listing
// filters on, and its JSON.
type sentMail struct {
	id     string
	source string
	body   []byte
}

func newMailbox() *mailbox {
	return &mailbox{byID: map[string]*sentMail{}}
}

// add keeps a message. v is its JSON shape, whose Id and Source are id and
// source.
func (m *mailbox) add(id, source string, v any) {
	// A string that is not valid UTF-8 is written with each invalid byte as
	// U+FFFD, so the message is listed and not dropped.
	body, err := json.Marshal(v, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		// The shapes are plain strings and slices, which always encode.
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	mail := &sentMail{id: id, source: source, body: body}
	if old, ok := m.byID[id]; ok {
		m.order = slices.DeleteFunc(m.order, func(s *sentMail) bool { return s == old })
	}

	m.byID[id] = mail
	m.order = append(m.order, mail)
}

// list appends `{"messages":[...]}` to b, with the messages whose id is id and
// whose Source is source; an empty filter matches every message, as
// LocalStack's on_get does.
func (m *mailbox) list(b []byte, id, source string) []byte {
	b = append(b, `{"messages":[`...)

	m.mu.RLock()
	defer m.mu.RUnlock()

	first := true

	for _, mail := range m.order {
		if (id != "" && mail.id != id) || (source != "" && mail.source != source) {
			continue
		}

		if !first {
			b = append(b, ',')
		}

		first = false
		b = append(b, mail.body...)
	}

	return append(b, "]}"...)
}

// clear drops every message.
func (m *mailbox) clear() {
	m.mu.Lock()
	defer m.mu.Unlock()

	clear(m.byID)
	m.order = nil
}

// remove drops the message whose id is id.
func (m *mailbox) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	old, ok := m.byID[id]
	if !ok {
		return
	}

	delete(m.byID, id)
	m.order = slices.DeleteFunc(m.order, func(s *sentMail) bool { return s == old })
}

// The JSON shapes of the kept messages, LocalStack's SentEmail as each send
// operation fills it, with its keys in the order LocalStack writes them.

// sentDestination is the Destination of a call, with only the lists it named.
type sentDestination struct {
	ToAddresses  []string `json:"ToAddresses,omitempty"`
	CcAddresses  []string `json:"CcAddresses,omitempty"`
	BccAddresses []string `json:"BccAddresses,omitempty"`
}

func destinationOf(d *api.Destination) *sentDestination {
	if d == nil {
		return &sentDestination{}
	}

	return &sentDestination{ToAddresses: d.ToAddresses, CcAddresses: d.CcAddresses, BccAddresses: d.BccAddresses}
}

// sentBody is the Body of a SendEmail message: each part null when the call
// left it out.
type sentBody struct {
	Text *string `json:"text_part"`
	HTML *string `json:"html_part"`
}

type sentEmail struct {
	ID          string           `json:"Id"`
	Region      string           `json:"Region"`
	Destination *sentDestination `json:"Destination"`
	Source      string           `json:"Source"`
	Subject     *string          `json:"Subject"`
	Body        sentBody         `json:"Body"`
	Timestamp   string           `json:"Timestamp"`
}

// setMessage fills in the subject and body of m, those m names.
func (s *sentEmail) setMessage(m *api.Message) {
	if m == nil {
		return
	}

	if m.Subject != nil {
		s.Subject = m.Subject.Data
	}

	if m.Body == nil {
		return
	}

	if m.Body.Text != nil {
		s.Body.Text = m.Body.Text.Data
	}

	if m.Body.Html != nil {
		s.Body.HTML = m.Body.Html.Data
	}
}

type sentTemplated struct {
	ID           string           `json:"Id"`
	Region       string           `json:"Region"`
	Source       string           `json:"Source"`
	Template     string           `json:"Template"`
	TemplateData string           `json:"TemplateData"`
	Destination  *sentDestination `json:"Destination"`
	Timestamp    string           `json:"Timestamp"`
}

type sentRaw struct {
	ID        string `json:"Id"`
	Region    string `json:"Region"`
	Source    string `json:"Source"`
	RawData   string `json:"RawData"`
	Timestamp string `json:"Timestamp"`
}

// mailTime is t as a kept message's Timestamp.
func mailTime(t time.Time) string {
	return t.UTC().Format(mailTimeLayout)
}
