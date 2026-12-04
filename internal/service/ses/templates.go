package ses

import (
	"context"
	"time"

	api "github.com/kylecannon/gostack/internal/api/ses"
	"github.com/kylecannon/gostack/internal/protocol"
)

// templateOf checks a CreateTemplate or UpdateTemplate template, with moto's
// checks in its order, and returns it as kept.
func templateOf(in *api.Template, now time.Time) (*template, error) {
	if in == nil {
		in = &api.Template{}
	}

	name := deref(in.TemplateName)
	if name == "" {
		return nil, validationError("1 validation error detected: Value null at 'template.templateName'" +
			"failed to satisfy constraint: Member must not be null")
	}

	return &template{
		Name: name, Subject: deref(in.SubjectPart), Text: deref(in.TextPart), HTML: deref(in.HtmlPart),
		Created: now.UTC(),
	}, nil
}

// errNoSubject is moto's answer to a template with no subject.
func errNoSubject() error { return invalidParameter("The subject must be specified.") }

// CreateTemplate adds a template.
func (p *Provider) CreateTemplate(ctx context.Context, in *api.CreateTemplateInput) (*api.CreateTemplateOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := templateOf(in.Template, p.now())
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.templates[t.Name]; ok {
		return nil, api.NewAlreadyExistsException("Duplicate Template Name.")
	}

	if t.Subject == "" {
		return nil, errNoSubject()
	}

	s.templates[t.Name] = t
	s.templateOrder = append(s.templateOrder, t.Name)

	return &api.CreateTemplateOutput{}, nil
}

// UpdateTemplate replaces a template.
func (p *Provider) UpdateTemplate(ctx context.Context, in *api.UpdateTemplateInput) (*api.UpdateTemplateOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := templateOf(in.Template, p.now())
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.templates[t.Name]; !ok {
		return nil, api.NewTemplateDoesNotExistException("Invalid Template Name.")
	}

	if t.Subject == "" {
		return nil, errNoSubject()
	}

	s.templates[t.Name] = t

	return &api.UpdateTemplateOutput{}, nil
}

// GetTemplate answers a template's parts.
func (p *Provider) GetTemplate(ctx context.Context, in *api.GetTemplateInput) (*api.GetTemplateOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.state.template(deref(in.TemplateName))
	if err != nil {
		return nil, err
	}

	out := &api.Template{TemplateName: new(t.Name), SubjectPart: new(t.Subject)}
	if t.Text != "" {
		out.TextPart = new(t.Text)
	}

	if t.HTML != "" {
		out.HtmlPart = new(t.HTML)
	}

	return &api.GetTemplateOutput{Template: out}, nil
}

// template returns a copy of the template named name.
func (s *State) template(name string) (template, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	t, ok := s.templates[name]
	if !ok {
		return template{}, api.NewTemplateDoesNotExistException("Invalid Template Name.")
	}

	return *t, nil
}

// ListTemplates lists every template in the order they were made, in one
// page.
func (p *Provider) ListTemplates(ctx context.Context, _ *api.ListTemplatesInput) (*api.ListTemplatesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]api.TemplateMetadata, 0, len(s.templateOrder))
	for _, name := range s.templateOrder {
		t := s.templates[name]
		out = append(out, api.TemplateMetadata{Name: new(t.Name), CreatedTimestamp: timeOf(t.Created)})
	}

	return &api.ListTemplatesOutput{TemplatesMetadata: out}, nil
}

// DeleteTemplate removes a template. One that does not exist is no error, as
// in LocalStack.
func (p *Provider) DeleteTemplate(ctx context.Context, in *api.DeleteTemplateInput) (*api.DeleteTemplateOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	c.state.removeTemplate(deref(in.TemplateName))
	c.state.mu.Unlock()

	return &api.DeleteTemplateOutput{}, nil
}

// TestRenderTemplate renders a template with the given data as a MIME
// message, moto's render_template.
func (p *Provider) TestRenderTemplate(
	ctx context.Context, in *api.TestRenderTemplateInput,
) (*api.TestRenderTemplateOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.state.template(deref(in.TemplateName))
	if err != nil {
		return nil, err
	}

	rendered, err := renderMessage(&t, deref(in.TemplateData), p.now())
	if err != nil {
		return nil, err
	}

	return &api.TestRenderTemplateOutput{RenderedTemplate: &rendered}, nil
}

// timeOf is t as a wire timestamp.
func timeOf(t time.Time) *protocol.Time {
	return &protocol.Time{Time: t}
}
