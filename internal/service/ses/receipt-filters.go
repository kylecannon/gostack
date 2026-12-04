package ses

import (
	"context"
	"net/netip"
	"regexp"
	"slices"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

const (
	filterBlock = "Block"
	filterAllow = "Allow"
)

// validCIDR reports whether s is an IPv4 address or an IPv4 range.
func validCIDR(s string) bool {
	prefix, err := netip.ParsePrefix(s)
	if err == nil {
		return prefix.Addr().Is4()
	}

	addr, err := netip.ParseAddr(s)

	return err == nil && addr.Is4()
}

var filterNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// CreateReceiptFilter adds an IP address filter. A filter's name is unique,
// its policy Block or Allow and its CIDR an IPv4 address or range.
func (p *Provider) CreateReceiptFilter(
	ctx context.Context, in *api.CreateReceiptFilterInput,
) (*api.CreateReceiptFilterOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	if in.Filter == nil || in.Filter.IpFilter == nil {
		return nil, invalidParameter("Filter and IpFilter are required.")
	}

	filter := *in.Filter
	name := deref(filter.Name)

	if !filterNamePattern.MatchString(name) || !alnum(name[0]) || !alnum(name[len(name)-1]) ||
		len(name) > maxRuleName {
		return nil, invalidParameter("Invalid filter name: " + name +
			". Names are 1 to 64 characters of letters, digits, '_' and '-', starting and ending with a letter or digit.")
	}

	policy := deref(filter.IpFilter.Policy)
	if policy != filterBlock && policy != filterAllow {
		return nil, invalidParameter("Invalid IP filter policy: " + policy + ". Valid values are: Block, Allow.")
	}

	if !validCIDR(deref(filter.IpFilter.Cidr)) {
		return nil, invalidParameter("Invalid IP address or CIDR range: " + deref(filter.IpFilter.Cidr))
	}

	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if slices.ContainsFunc(s.filters, func(f api.ReceiptFilter) bool { return deref(f.Name) == name }) {
		return nil, api.NewAlreadyExistsException("Filter already exists: " + name)
	}

	s.filters = append(s.filters, filter)

	return &api.CreateReceiptFilterOutput{}, nil
}

// ListReceiptFilters lists the IP address filters in the order they were made.
func (p *Provider) ListReceiptFilters(
	ctx context.Context, _ *api.ListReceiptFiltersInput,
) (*api.ListReceiptFiltersOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	return &api.ListReceiptFiltersOutput{Filters: slices.Clone(c.state.filters)}, nil
}

// DeleteReceiptFilter removes a filter. One that does not exist is no error.
func (p *Provider) DeleteReceiptFilter(
	ctx context.Context, in *api.DeleteReceiptFilterInput,
) (*api.DeleteReceiptFilterOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.FilterName)

	c.state.mu.Lock()
	c.state.filters = slices.DeleteFunc(c.state.filters, func(f api.ReceiptFilter) bool { return deref(f.Name) == name })
	c.state.mu.Unlock()

	return &api.DeleteReceiptFilterOutput{}, nil
}
