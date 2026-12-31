package asl

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
)

// itemReader is a Map state's ItemReader: the S3 call that reads the items
// and, with a ReaderConfig, how its output becomes them.
type itemReader struct {
	call   *resourceCall
	config *readerConfig
}

// resourceCall is the resource of an ItemReader or a ResultWriter: an S3 API
// action, such as getObject, and the Parameters template it is called with,
// or the Arguments of a JSONata state.
type resourceCall struct {
	action     string
	parameters any
	arguments  *queryTemplate
}

// readerConfig is an ItemReader's ReaderConfig.
type readerConfig struct {
	inputType      string
	headerLocation string
	headers        []string
	maxItems       int64
	maxItemsPath   string
	// queries are the fields of a JSONata state's ReaderConfig.
	queries queryFields
	// refused is a field that holds an expression and takes none, "" for no
	// such field. Read as text it would give the wrong items.
	refused string
}

// toleranceDecl is a Map state's ToleratedFailureCount and
// ToleratedFailurePercentage, each a value or a path.
type toleranceDecl struct {
	count          int64
	countPath      string
	percentage     float64
	percentagePath string
	// hasCount and hasPercentage are set when the state names that
	// threshold, as a value or a path. A state that names neither tolerates
	// no failure.
	hasCount, hasPercentage bool
}

// statesExceedTolerance is the error a map run whose failed items pass its
// tolerated failure threshold fails with, and exceedToleranceCause its cause,
// as AWS's TestState snapshot records them.
const (
	statesExceedTolerance = "States.ExceedToleratedFailureThreshold"
	exceedToleranceCause  = "The specified tolerated failure threshold was exceeded"
)

// maxItemsLimit is the most items an ItemReader hands on, and what a MaxItems
// of 0 stands for.
const maxItemsLimit = 100_000_000

// Map run statuses.
const (
	MapRunRunning   = "RUNNING"
	MapRunSucceeded = "SUCCEEDED"
	MapRunFailed    = "FAILED"
	MapRunAborted   = "ABORTED"
)

// statesItemReaderFailed is the error an ItemReader fails with.
const statesItemReaderFailed = "States.ItemReaderFailed"

// MapRun is the run of a distributed Map state, as DescribeMapRun and
// ListMapRuns tell of it.
type MapRun struct {
	ARN string
	// MachineARN is the machine's ARN with the run's label, or the first
	// UUID of its ARN, after a slash.
	MachineARN                 string
	ExecutionARN               string
	Status                     string
	Start, Stop                time.Time
	MaxConcurrency             int64
	ToleratedFailureCount      int64
	ToleratedFailurePercentage float64
	Items, Executions          MapRunCounts
	// Redrives is how many times the run was redriven, and RedriveDate when it
	// was last.
	Redrives    int32
	RedriveDate time.Time
	// index is where the run is among those of its execution.
	index int
}

// MapRunCounts counts the items or the child executions of a map run.
type MapRunCounts struct {
	Aborted, Failed, Pending, ResultsWritten, Running, Succeeded, TimedOut, Total int64
	// PendingRedrive are those that did not succeed and wait to run again after
	// a redrive, and FailuresNotRedrivable those of Failed that never will.
	PendingRedrive, FailuresNotRedrivable int64
}

// opened counts n that start to run, or run again after a redrive when they
// were anything but waiting.
func (c *MapRunCounts) opened(n int64, was partState) {
	if was == partWaiting {
		c.Total += n
	} else {
		c.PendingRedrive -= n
	}

	c.Running += n
}

// ended counts n that have ended in the state s.
func (c *MapRunCounts) ended(n int64, s partState) {
	switch s {
	case partSucceeded:
		c.Succeeded += n
		c.ResultsWritten += n
	case partAborted:
		c.Aborted += n
	case partLost:
		c.Failed += n
		c.FailuresNotRedrivable += n
	case partFailed:
		c.Failed += n
	default:
		// One that waits or runs has not ended.
	}
}

// redriven counts what did not succeed as waiting to run again, but for what
// cannot.
func (c *MapRunCounts) redriven() {
	c.PendingRedrive = c.Failed - c.FailuresNotRedrivable + c.Aborted
	c.Failed, c.Aborted = c.FailuresNotRedrivable, 0
}

// settle counts the children of m's map run, which has ended: those that run as
// aborted, and those that were to run again as what they were. The latter have
// not been opened since.
func (m *mapRun) settle() {
	items, executions := &m.rec.Items, &m.rec.Executions

	for _, c := range []*MapRunCounts{items, executions} {
		c.Aborted += c.Running
		c.Running = 0
	}

	if executions.PendingRedrive == 0 {
		return
	}

	states := m.progress.children.states

	for i := m.next; i < len(states); i++ {
		if states[i].redrivable() {
			items.ended(m.itemsIn(i), states[i])
			executions.ended(1, states[i])
		}
	}

	items.PendingRedrive, executions.PendingRedrive = 0, 0
}

// stopped ends m's map run as cut short with status.
func (m *mapRun) stopped(status string, now time.Time) {
	m.settle()
	m.rec.Status, m.rec.Stop = status, now
}

// MapRun returns the map run arn of x, and whether x has it.
func (x *Execution) MapRun(arn string) (MapRun, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()

	for _, r := range x.mapRuns {
		if r.ARN == arn {
			return *r, true
		}
	}

	return MapRun{}, false
}

// MapRuns returns the runs of the distributed Map states x has entered, in
// the order they started.
func (x *Execution) MapRuns() []MapRun {
	x.mu.Lock()
	defer x.mu.Unlock()

	out := make([]MapRun, len(x.mapRuns))
	for i, r := range x.mapRuns {
		out[i] = *r
	}

	return out
}

// readResourceCall reads the resource o, the value of the field at of st.
func (st *State) readResourceCall(o *Object, at string) *resourceCall {
	c := &resourceCall{}
	if o == nil {
		return c
	}

	resource, _ := str(o, "Resource")
	c.action = resource[strings.LastIndexByte(resource, ':')+1:]

	if st.queries != nil {
		c.arguments = readQueries(o, at+"/")[fieldArguments]
	} else {
		c.parameters, _ = o.Get("Parameters")
	}

	return c
}

// readItemReader reads the ItemReader o, the value of the field at of st.
func (st *State) readItemReader(o *Object, at string) *itemReader {
	r := &itemReader{call: st.readResourceCall(o, at)}
	if o == nil {
		return r
	}

	v, _ := o.Get("ReaderConfig")

	co, ok := v.(*Object)
	if !ok {
		return r
	}

	c := &readerConfig{headerLocation: "FIRST_ROW"}
	c.inputType, _ = str(co, "InputType")

	if loc, ok := str(co, "CSVHeaderLocation"); ok {
		c.headerLocation = loc
	}

	headers, _ := co.Get("CSVHeaders")
	list, _ := headers.([]any)

	for _, h := range list {
		s, _ := h.(string)
		c.headers = append(c.headers, s)
	}

	if st.queries != nil {
		at += "/ReaderConfig/"
		c.queries = readQueries(co, at)

		for _, name := range []string{"InputType", "CSVHeaderLocation", "CSVHeaders"} {
			if c.refused == "" && !compileTemplate(co.Value(name), name).isLiteral() {
				c.refused = at + name
			}
		}
	} else {
		c.maxItems, _ = integer(co, fieldMaxItems)
		c.maxItemsPath, _ = str(co, "MaxItemsPath")
	}

	r.config = c

	return r
}

func readTolerance(o *Object) toleranceDecl {
	var t toleranceDecl

	t.count, _ = integer(o, fieldToleratedCount)
	t.countPath, _ = str(o, "ToleratedFailureCountPath")
	t.percentagePath, _ = str(o, "ToleratedFailurePercentagePath")

	_, count := o.Get(fieldToleratedCount)
	_, percentage := o.Get(fieldToleratedPercentage)
	t.hasCount = count || t.countPath != ""
	t.hasPercentage = percentage || t.percentagePath != ""

	switch v, _ := o.Get(fieldToleratedPercentage); n := v.(type) {
	case int64:
		t.percentage = float64(n)
	case float64:
		t.percentage = n
	default:
	}

	return t
}

// pyInt reads v as LocalStack does a count from a path: an integer, or a
// string int() takes.
func pyInt(v any) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case bool:
		if t {
			return 1, true
		}

		return 0, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)

		return n, err == nil
	default:
		return 0, false
	}
}

// pathValueText is a value a path found, as a cause quotes it: a string as
// it is, anything else as JSON.
func pathValueText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}

	return Compact(v)
}

// tolerance reads the tolerated failure count and percentage of a Map state.
// A failure follows h, the context of the frame LocalStack reads them in.
func (f *frame) tolerance(st *State, h *histCtx, input any) (int64, float64, error) {
	if st.queries != nil {
		return f.query.tolerance(h, st)
	}

	t := st.tolerance
	count, percentage := t.count, t.percentage

	if t.countPath != "" {
		v, err := f.scope(input).sample(t.countPath)
		if err != nil {
			return 0, 0, err
		}

		n, ok := pyInt(v)

		switch {
		case !ok:
			return 0, 0, f.newFailure(h, evExecutionFailed, statesRuntime,
				"The ToleratedFailureCountPath field refers to value \""+pathValueText(v)+
					"\" which is not a valid integer: "+t.countPath)
		case n < 0:
			return 0, 0, f.newFailure(h, evExecutionFailed, statesRuntime, "ToleratedFailureCount cannot be negative.")
		}

		count = n
	}

	if t.percentagePath != "" {
		v, err := f.scope(input).sample(t.percentagePath)
		if err != nil {
			return 0, 0, err
		}

		p, ok := v.(float64)
		if n, isInt := pyInt(v); isInt {
			p, ok = float64(n), true
		}

		switch {
		case !ok:
			return 0, 0, f.newFailure(h, evExecutionFailed, statesRuntime,
				"The ToleratedFailurePercentagePath field refers to value \""+pathValueText(v)+
					"\" which is not a valid float: "+t.percentagePath)
		case p < 0 || p > 100:
			return 0, 0, f.newFailure(h, evExecutionFailed, statesRuntime,
				"ToleratedFailurePercentage must be between 0 and 100.")
		}

		percentage = p
	}

	return count, percentage, nil
}

// newMapRun records the run of a distributed Map state that starts now.
func (x *Execution) newMapRun(label string, maxConcurrency, count int64, percentage float64) *MapRun {
	part := label
	if part == "" {
		part = NewUUID()
	}

	machine := x.cfg.MachineARN
	r := &MapRun{
		ARN:        strings.ReplaceAll(machine, ":stateMachine:", ":mapRun:") + "/" + part + ":" + NewUUID(),
		MachineARN: machine + "/" + part, ExecutionARN: x.cfg.ARN, Status: MapRunRunning, Start: x.host.Now(),
		MaxConcurrency: maxConcurrency, ToleratedFailureCount: count, ToleratedFailurePercentage: percentage,
		index: len(x.mapRuns),
	}
	x.mapRuns = append(x.mapRuns, r)

	return r
}

// distribute runs the items of m as a map run: started and ended in the
// execution's history, its items read by the ItemReader when there is one,
// and each item's events left out of the history.
func (m *mapRun) distribute() {
	x := m.x
	m.rec = x.newMapRun(m.st.Label, m.limit, m.tolerated.count, m.tolerated.percentage)
	m.register()

	if m.f.kept() {
		m.progress = &progress{size: len(m.items), children: &childProgress{run: m}}
		m.f.progress = m.progress
	}

	x.addEvent(m.tf, "MapRunStarted", func(ev *sfnapi.HistoryEvent) {
		ev.MapRunStartedEventDetails = &sfnapi.MapRunStartedEventDetails{MapRunArn: new(m.rec.ARN)}
	}, false)

	m.gather()
}

// register makes m the one that runs its map run, which UpdateMapRun, the end of
// the execution and a cancel of the frame find it by.
func (m *mapRun) register() {
	m.f.onCancel = m.cancelled

	if m.x.going == nil {
		m.x.going = map[string]*mapRun{}
	}

	m.x.going[m.rec.ARN] = m
}

// gather reads the items of m when it has an ItemReader, puts them into batches
// when it has an ItemBatcher, and starts m.
func (m *mapRun) gather() {
	if m.st.ItemReader != nil {
		items, err := m.f.readItems(m.st, m.tf, m.input)
		if err != nil {
			m.finish(err)

			return
		}

		m.items = items
	}

	m.total = int64(len(m.items))

	if m.st.ItemBatcher == nil {
		m.start()

		return
	}

	b, err := m.newBatcher()
	if err != nil {
		m.finish(err)

		return
	}

	m.batch(b, 0, m.start)
}

// aborted is the failure of m when the execution halts.
func (m *mapRun) aborted() *Failure {
	return &Failure{Event: evMapIterationAborted, Name: new(evMapIterationAborted), state: m.st.Name}
}

// cancelled ends m's map run when the frame of its Map state is cancelled,
// by a failed sibling branch: nothing else would end it. Nothing in the run
// failed, so it reads ABORTED.
func (m *mapRun) cancelled() {
	if m.over {
		return
	}

	m.over = true
	delete(m.x.going, m.rec.ARN)
	m.stopped(MapRunAborted, m.x.host.Now())
}

// runEnded records the end of m's map run: err is why it failed, nil when it
// succeeded.
func (m *mapRun) runEnded(err error) {
	x := m.x
	m.rec.Stop = x.host.Now()

	if err == nil {
		m.rec.Status = MapRunSucceeded
		x.addEvent(m.tf, "MapRunSucceeded", nil, false)

		return
	}

	m.rec.Status = MapRunFailed
	if x.halt == haltStopped {
		m.rec.Status = MapRunAborted
	}

	if x.halt != haltNone {
		return
	}

	d := &sfnapi.MapRunFailedEventDetails{}
	if fl, ok := err.(*Failure); ok { //nolint:errorlint // a Failure travels unwrapped.
		if fl.errorName() != "" {
			d.Error = fl.Name
		}

		if fl.Cause != nil && *fl.Cause != "" {
			d.Cause = fl.Cause
		}
	}

	x.addEvent(m.tf, "MapRunFailed", func(ev *sfnapi.HistoryEvent) { ev.MapRunFailedEventDetails = d }, false)
}

// itemEnded counts the end of the job of item idx in m's map run, with its
// result, and reports whether its worker goes on. A failed item leaves a
// null result and the run goes on.
func (m *mapRun) itemEnded(job *frame, idx int, err error) bool {
	s := partSucceeded

	switch {
	case err == nil && job.status == frameEnded:
		m.results[idx] = job.input
	case m.x.halt != haltNone:
		s = partAborted
	default:
		s = job.failedAs()
	}

	n := m.itemsIn(idx)
	m.rec.Items.Running -= n
	m.rec.Executions.Running--
	m.rec.Items.ended(n, s)
	m.rec.Executions.ended(1, s)
	m.progress.ofChildren().ended(idx, job, s)

	switch {
	case m.x.halt != haltNone:
		m.finish(m.aborted())

		return false
	case s != partSucceeded && m.intolerable():
		m.finish(m.exceeded())

		return false
	}

	m.closed++

	if m.next >= len(m.items) {
		if m.closed == len(m.items) {
			m.finish(nil)
		}

		return false
	}

	return true
}

// intolerable reports whether the failed items of m's map run pass its
// threshold, as AWS documents it: more failed items than ToleratedFailureCount,
// or a larger share of all items than ToleratedFailurePercentage, whichever
// the state names; any failed item when it names neither. Those that wait to run
// again after a redrive are not among them. LocalStack records the threshold and
// never applies it.
func (m *mapRun) intolerable() bool {
	t, failed := m.tolerated, m.rec.Items.Failed

	switch {
	case !t.hasCount && !t.hasPercentage:
		return failed > 0
	case t.hasCount && failed > t.count:
		return true
	case t.hasPercentage && m.total > 0:
		return float64(failed)*100/float64(m.total) > t.percentage
	default:
		return false
	}
}

// exceeded is the failure of m when intolerable holds.
func (m *mapRun) exceeded() *Failure {
	return &Failure{
		Event: "MapRunFailed", Name: new(statesExceedTolerance), Cause: new(exceedToleranceCause), States: true,
		state: m.st.Name, source: m.tf.source,
	}
}

// resourceParameters are what call is made with: its Parameters filled from
// input, or its Arguments evaluated, a failure of which follows h.
func (f *frame) resourceParameters(call *resourceCall, h *histCtx, input any) (any, error) {
	switch {
	case call.arguments != nil:
		return f.query.value(h, call.arguments)
	case call.parameters != nil:
		return f.scope(input).template(call.parameters)
	default:
		return NewObject(), nil
	}
}

// callReader makes the S3 call of an ItemReader with its parameters filled
// from input.
func (f *frame) callReader(call *resourceCall, h *histCtx, input any) (any, error) {
	params, err := f.resourceParameters(call, h, input)
	if err != nil {
		return nil, err
	}

	return f.x.host.S3(call.action, params) //nolint:wrapcheck // the host's Python exception is the failure's cause.
}

// readItems runs the ItemReader of st with input and returns the items it
// reads. A failure follows h.
func (f *frame) readItems(st *State, h *histCtx, input any) ([]any, error) {
	r := st.ItemReader

	maxItems := int64(maxItemsLimit)

	if r.config != nil {
		if r.config.refused != "" {
			return nil, valueError("The field '" + r.config.refused + "' does not take a JSONata expression.")
		}

		n, err := f.maxItems(r.config, h, input)
		if err != nil {
			return nil, err
		}

		maxItems = n
	}

	out, err := f.callReader(r.call, h, input)
	if err != nil {
		return nil, err
	}

	if r.config == nil {
		items, ok := out.([]any)
		if !ok {
			return nil, typeError("'" + pyTypeName(out) + "' object is not a list of items")
		}

		return items, nil
	}

	text, ok := out.(string)
	if !ok {
		return nil, typeError("the JSON object must be str, bytes or bytearray, not " + pyTypeName(out))
	}

	if r.config.inputType == "CSV" {
		return f.csvItems(text, r.config, maxItems, h)
	}

	v, err := ParseJSON(text)
	if err != nil {
		return nil, &pyError{kind: "JSONDecodeError", msg: err.Error()}
	}

	items, ok := v.([]any)
	if !ok {
		return nil, f.newFailure(h, evTaskFailed, statesItemReaderFailed, "Attempting to map over non-iterable node.")
	}

	if int64(len(items)) > maxItems {
		items = items[:maxItems]
	}

	return items, nil
}

// maxItems is the MaxItems of a ReaderConfig, read from its path when it has
// one: 0 and anything over maxItemsLimit are maxItemsLimit.
func (f *frame) maxItems(c *readerConfig, h *histCtx, input any) (int64, error) {
	n := c.maxItems

	if c.queries != nil {
		var err error

		n, err = f.query.count(h, c.queries[fieldMaxItems])
		if err != nil {
			return 0, err
		}
	}

	if c.maxItemsPath != "" {
		v, err := f.scope(input).sample(c.maxItemsPath)
		if err != nil {
			return 0, err
		}

		m, ok := pyInt(v)

		switch {
		case !ok:
			return 0, f.newFailure(h, evExecutionFailed, statesItemReaderFailed,
				"The MaxItemsPath field refers to value '"+pathValueText(v)+"' which is not a valid integer: "+
					c.maxItemsPath)
		case m < 0:
			return 0, f.newFailure(h, "MapRunFailed", statesItemReaderFailed, "field MaxItems must be positive")
		}

		n = m
	}

	if n == 0 || n > maxItemsLimit {
		n = maxItemsLimit
	}

	return n, nil
}

// csvItems are the rows of a CSV text as objects keyed by its headers, at
// most maxItems of them. Keys that are not all letters come first, each
// group in order, as LocalStack sorts them.
func (f *frame) csvItems(text string, c *readerConfig, maxItems int64, h *histCtx) ([]any, error) {
	rows := csvRows(text)

	headers := c.headers
	if c.headerLocation != "GIVEN" {
		if len(rows) == 0 {
			return nil, &pyError{kind: "StopIteration", msg: ""}
		}

		headers, rows = rows[0], rows[1:]
	}

	seen := make(map[string]struct{}, len(headers))
	for _, name := range headers {
		seen[name] = struct{}{}
	}

	if len(seen) < len(headers) {
		return nil, f.newFailure(h, evTaskFailed, statesItemReaderFailed, "CSV headers cannot contain duplicates.")
	}

	if int64(len(rows)) > maxItems {
		rows = rows[:maxItems]
	}

	order := make([]int, len(headers))
	for i := range order {
		order[i] = i
	}

	slices.SortFunc(order, func(a, b int) int {
		ka, kb := isAlpha(headers[a]), isAlpha(headers[b])
		if ka != kb {
			if kb {
				return -1
			}

			return 1
		}

		return strings.Compare(headers[a], headers[b])
	})

	items := make([]any, 0, len(rows))

	for _, row := range rows {
		o := NewObject()

		for _, i := range order {
			v := ""
			if i < len(row) {
				v = row[i]
			}

			o.Set(headers[i], v)
		}

		items = append(items, o)
	}

	return items, nil
}

// isAlpha is Python's str.isalpha: s is not empty and all letters.
func isAlpha(s string) bool {
	if s == "" {
		return false
	}

	for _, r := range s {
		if !unicode.IsLetter(r) {
			return false
		}
	}

	return true
}

// csv parser states, those of Python's csv module.
const (
	csvStartRecord = iota
	csvStartField
	csvInField
	csvInQuoted
	csvQuoteInQuoted
)

// csvRows splits text into rows the way Python's csv.reader does in its
// default dialect: a comma between fields, a double quote around a field
// that holds one, doubled inside it, and a blank line as an empty row.
func csvRows(text string) [][]string {
	r := &csvReader{text: text}

	for i := 0; i < len(text); i++ {
		i = r.next(i)
	}

	if r.state != csvStartRecord {
		r.save()

		r.rows = append(r.rows, r.row)
	}

	return r.rows
}

// csvReader is the state of csvRows.
type csvReader struct {
	text  string
	rows  [][]string
	row   []string
	field []byte
	state int
}

func (r *csvReader) save() {
	r.row = append(r.row, string(r.field))
	r.field = r.field[:0]
}

// endRow ends the row at the line break text[i] and returns the index of its
// last byte, a CR LF being one break.
func (r *csvReader) endRow(i int) int {
	r.rows = append(r.rows, r.row)
	r.row = nil
	r.state = csvStartRecord

	if r.text[i] == '\r' && i+1 < len(r.text) && r.text[i+1] == '\n' {
		return i + 1
	}

	return i
}

// next reads text[i] and returns the index of the last byte it read.
func (r *csvReader) next(i int) int {
	c := r.text[i]

	if (c == '\n' || c == '\r') && r.state != csvInQuoted {
		if r.state == csvStartRecord {
			r.row = []string{}
		} else {
			r.save()
		}

		return r.endRow(i)
	}

	switch r.state {
	case csvStartRecord, csvStartField:
		switch c {
		case '"':
			r.state = csvInQuoted
		case ',':
			r.save()
			r.state = csvStartField
		default:
			r.field = append(r.field, c)
			r.state = csvInField
		}
	case csvInField:
		r.inField(c)
	case csvInQuoted:
		if c == '"' {
			r.state = csvQuoteInQuoted
		} else {
			r.field = append(r.field, c)
		}
	case csvQuoteInQuoted:
		if c == '"' {
			r.field = append(r.field, c)
			r.state = csvInQuoted
		} else {
			r.inField(c)
		}
	default:
	}

	return i
}

// inField reads c in an unquoted field, or after a quoted one's closing
// quote, as Python does.
func (r *csvReader) inField(c byte) {
	if c == ',' {
		r.save()
		r.state = csvStartField

		return
	}

	r.field = append(r.field, c)
	r.state = csvInField
}

// manifest is the manifest.json a ResultWriter writes, as LocalStack writes
// it: no result files.
type manifest struct {
	DestinationBucket any           `json:"DestinationBucket"`
	MapRunArn         string        `json:"MapRunArn"`
	ResultFiles       manifestFiles `json:"ResultFiles"`
}

type manifestFiles struct {
	Failed    []string `json:"FAILED"`
	Pending   []string `json:"PENDING"`
	Succeeded []string `json:"SUCCEEDED"`
}

// writeResults runs the ResultWriter of m's state: it writes the run's
// manifest to S3 and returns the state's result, where the manifest is.
func (m *mapRun) writeResults() (any, error) {
	w := m.st.ResultWriter

	params, err := m.f.resourceParameters(w, m.tf, m.input)
	if err != nil {
		return nil, err
	}

	p, _ := params.(*Object)
	if p == nil {
		p = NewObject()
	}

	bucket, ok := p.Get("Bucket")
	if !ok {
		return nil, &pyError{kind: pyKeyError, msg: "'Bucket'"}
	}

	pv, ok := p.Get("Prefix")
	if !ok {
		return nil, &pyError{kind: pyKeyError, msg: "'Prefix'"}
	}

	prefix, _ := pv.(string)
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	arn := m.rec.ARN
	key := prefix + arn[strings.LastIndexByte(arn, ':')+1:] + "/manifest.json"

	var body bytes.Buffer

	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")

	err = enc.Encode(manifest{
		DestinationBucket: bucket, MapRunArn: arn,
		ResultFiles: manifestFiles{Failed: []string{}, Pending: []string{}, Succeeded: []string{}},
	})
	if err != nil {
		return nil, typeError(err.Error())
	}

	_, err = m.x.host.S3(w.action, obj("Bucket", bucket, "Key", key,
		"Body", strings.TrimSuffix(body.String(), "\n")))
	if err != nil {
		return nil, err //nolint:wrapcheck // the host's Python exception is the failure's cause.
	}

	return obj("MapRunArn", arn, "ResultWriterDetails", obj("Bucket", bucket, "Key", key)), nil
}
