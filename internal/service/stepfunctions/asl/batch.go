package asl

// itemBatcher is a distributed Map state's ItemBatcher: how many items, and
// how many bytes of them, one child execution takes, and what it gets besides
// them.
type itemBatcher struct {
	maxItems, maxBytes         int64
	maxItemsPath, maxBytesPath string
	input                      any
	// queries are the fields of a JSONata state's ItemBatcher.
	queries queryFields
}

// readItemBatcher reads the ItemBatcher o, the value of the field at of st.
func (st *State) readItemBatcher(o *Object, at string) *itemBatcher {
	b := &itemBatcher{}

	switch {
	case o == nil:
	case st.queries != nil:
		b.queries = readQueries(o, at+"/")
	default:
		b.maxItems, _ = integer(o, fieldMaxItemsPerBatch)
		b.maxBytes, _ = integer(o, fieldMaxBytesPerBatch)
		b.maxItemsPath, _ = str(o, fieldMaxItemsPerBatch+"Path")
		b.maxBytesPath, _ = str(o, fieldMaxBytesPerBatch+"Path")
		b.input, _ = o.Get(fieldBatchInput)
	}

	return b
}

// batchLimits are the most items and the most bytes of a batch. AWS takes as
// many items as fit when the state sets no number of them, and 256 KiB when
// it sets no size.
func (m *mapRun) batchLimits() (items, bytes int64, err error) {
	b := m.st.ItemBatcher

	if b.queries != nil {
		items, err = m.f.query.positive(m.tf, b.queries[fieldMaxItemsPerBatch])
		if err == nil {
			bytes, err = m.f.query.positive(m.tf, b.queries[fieldMaxBytesPerBatch])
		}
	} else {
		items, err = m.batchLimit(b.maxItems, b.maxItemsPath, fieldMaxItemsPerBatch)
		if err == nil {
			bytes, err = m.batchLimit(b.maxBytes, b.maxBytesPath, fieldMaxBytesPerBatch)
		}
	}

	if items == 0 {
		items = m.total
	}

	if bytes == 0 || bytes > maxStateBytes {
		bytes = maxStateBytes
	}

	return items, bytes, err
}

// batchLimit is the limit of a JSONPath state called field: literal, or what
// path finds.
func (m *mapRun) batchLimit(literal int64, path, field string) (int64, error) {
	if path == "" {
		return literal, nil
	}

	v, err := m.f.scope(m.input).sample(path)
	if err != nil {
		return 0, err
	}

	n, ok := pyInt(v)
	if !ok || n <= 0 {
		return 0, m.f.newFailure(m.tf, evExecutionFailed, statesRuntime, "The "+field+"Path field refers to value \""+
			pathValueText(v)+"\" which is not a valid integer: "+path)
	}

	return n, nil
}

// batchInput is an object of the BatchInput of the ItemBatcher, evaluated,
// and the member Items, empty yet.
func (m *mapRun) batchInput() (*Object, error) {
	var (
		b   = m.st.ItemBatcher
		o   = NewObject()
		v   any
		err error
	)

	switch t := b.queries[fieldBatchInput]; {
	case t != nil:
		v, err = m.f.query.value(m.tf, t)
	case b.input != nil:
		v, err = m.f.scope(m.input).template(b.input)
	default:
		return obj(fieldItems, []any{}), nil
	}

	if err != nil {
		return nil, err
	}

	o.Set(fieldBatchInput, v)
	o.Set(fieldItems, []any{})

	return o, nil
}

// batch puts the items of m, each as the state's ItemSelector makes it, into
// batches, which become the items m runs. A batch holds at least one item,
// however large that is.
func (m *mapRun) batch() error {
	maxItems, maxBytes, err := m.batchLimits()
	if err != nil {
		return err
	}

	empty, err := m.batchInput()
	if err != nil {
		return err
	}

	var (
		overhead = int64(len(Compact(empty)))
		batches  []any
		batch    []any
		size     int64
	)

	flush := func() {
		if len(batch) > 0 {
			b, _ := clone(empty).(*Object)
			b.Set(fieldItems, batch)
			batches, m.sizes = append(batches, b), append(m.sizes, int64(len(batch)))
		}

		batch, size = nil, overhead
	}

	flush()

	for i, item := range m.items {
		v, err := m.itemInput(itemContext(m.f.ctx, i, item), m.tf, item)
		if err != nil {
			return err
		}

		// Every item but the first of a batch has a comma before it.
		n := int64(len(Compact(v)))
		if len(batch) > 0 && (int64(len(batch)) >= maxItems || size+1+n > maxBytes) {
			flush()
		}

		if len(batch) > 0 {
			n++
		}

		batch, size = append(batch, v), size+n
	}

	flush()

	m.items = batches

	return nil
}

// itemsIn is how many items of the dataset the item idx of m stands for.
func (m *mapRun) itemsIn(idx int) int64 {
	if m.sizes == nil {
		return 1
	}

	return m.sizes[idx]
}

// itemContext is the context object ctx with the Map member of the item, the
// one at idx.
func itemContext(ctx *Object, idx int, item any) *Object {
	c := NewObject()

	for _, k := range ctx.Keys() {
		c.Set(k, ctx.Value(k))
	}

	c.Set("Map", mapContext(idx, item))

	return c
}

// mapContext is the Map member of the context object of the item at idx.
func mapContext(idx int, item any) *Object {
	return obj("Item", obj("Index", int64(idx), "Value", clone(item)))
}
