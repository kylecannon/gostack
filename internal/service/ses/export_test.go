package ses

// ClearMailbox empties the mailbox, for a benchmark that sends without end.
func (p *Provider) ClearMailbox() {
	p.mailbox.clear()
}
