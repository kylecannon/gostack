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
		v, err = m.f.query.payload(m.tf, fieldBatchInput, t)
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

// batcher is how far a Map state has put its items into batches.
type batcher struct {
	maxItems, maxBytes int64
	// empty is a batch without items, and overhead its size.
	empty    *Object
	overhead int64
	// batch is the one being filled, size its size, batches those before it
	// and sizes how many items each of them has.
	batch   []any
	size    int64
	batches []any
	sizes   []int64
}

func (m *mapRun) newBatcher() (*batcher, error) {
	maxItems, maxBytes, err := m.batchLimits()
	if err != nil {
		return nil, err
	}

	empty, err := m.batchInput()
	if err != nil {
		return nil, err
	}

	overhead := int64(len(Compact(empty)))

	return &batcher{maxItems: maxItems, maxBytes: maxBytes, empty: empty, overhead: overhead, size: overhead}, nil
}

// batch puts the items of m from next on, each as the state's ItemSelector
// makes it, into batches, which become the items m runs, and calls start. It
// lets others in between two items as work does, and a halt of the execution
// ends m before a batch is opened.
func (m *mapRun) batch(b *batcher, next int, start func()) {
	x := m.x

	for ; m.live() && next < len(m.items); next++ {
		if x.halt != haltNone {
			m.finish(m.aborted())

			return
		}

		if x.steps >= stepBudget {
			x.schedule(func() { m.batch(b, next, start) })

			return
		}

		x.steps++

		v, err := m.itemInput(itemContext(m.f.ctx, next, m.items[next]), m.tf, m.items[next])
		if err != nil {
			m.finish(err)

			return
		}

		b.add(v)
	}

	if m.live() {
		b.flush()
		m.items, m.sizes = b.batches, b.sizes
		start()
	}
}

// add puts v into the batch being filled, or into the next one when it has no
// room for v. A batch holds at least one item, however large that is.
func (b *batcher) add(v any) {
	// Every item but the first of a batch has a comma before it.
	n := int64(len(Compact(v)))
	if len(b.batch) > 0 && (int64(len(b.batch)) >= b.maxItems || b.size+1+n > b.maxBytes) {
		b.flush()
	}

	if len(b.batch) > 0 {
		n++
	}

	b.batch, b.size = append(b.batch, v), b.size+n
}

// flush ends the batch being filled.
func (b *batcher) flush() {
	if len(b.batch) > 0 {
		b.batches, b.sizes = append(b.batches, batchLike(b.empty, b.batch)), append(b.sizes, int64(len(b.batch)))
	}

	b.batch, b.size = nil, b.overhead
}

// batchLike is a batch of items with the BatchInput of batch, which the two
// share: open copies the batch it runs.
func batchLike(batch *Object, items any) *Object {
	o := NewObject()
	for _, k := range batch.Keys() {
		o.Set(k, batch.Value(k))
	}

	o.Set(fieldItems, items)

	return o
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
