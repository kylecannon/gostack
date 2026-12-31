package asl

// MapRunUpdate is what UpdateMapRun changes of a map run: a nil member stays
// as it is.
type MapRunUpdate struct {
	MaxConcurrency             *int64
	ToleratedFailureCount      *int64
	ToleratedFailurePercentage *float64
}

// UpdateMapRun changes the map run arn of x and reports whether the run was
// still going. When it returns, the run obeys the new values: it has opened
// the items a higher concurrency leaves room for, as many as one turn takes,
// or has failed when the failures it has pass a new tolerance.
//
// The change is made in a turn of x, so that nothing of x moves while it is
// made: it takes the turn's lock, then x.mu, so a caller holds neither. It
// waits for the turn before, which an expression of a JSONata state can hold
// for a second, so a caller holds no lock of a State either: every other call
// on that State would wait as long.
//
// A turn goes on with whatever the execution has queued, which may be the rest
// of the run, and can end the execution, whose Config.OnEnd takes the State's
// lock for an express one. It has a goroutine of its own, as Start's has, which
// ends when the execution parks or stops; the caller waits for the change alone.
func (x *Execution) UpdateMapRun(arn string, u MapRunUpdate) bool {
	var (
		going   bool
		changed = make(chan struct{})
	)

	go x.turn(func() {
		// A panic ends the execution, and must not leave the caller waiting.
		defer close(changed)

		going = x.changeMapRun(arn, u)
	})

	<-changed

	return going
}

// changeMapRun is UpdateMapRun in the turn x is in.
func (x *Execution) changeMapRun(arn string, u MapRunUpdate) bool {
	m := x.going[arn]
	// A halted execution may have its Map states still to end.
	if m == nil || x.halt != haltNone {
		return false
	}

	if n := u.MaxConcurrency; n != nil {
		m.limit, m.rec.MaxConcurrency = *n, *n
	}

	if n := u.ToleratedFailureCount; n != nil {
		m.tolerated.count, m.tolerated.hasCount = *n, true
		m.rec.ToleratedFailureCount = *n
	}

	if n := u.ToleratedFailurePercentage; n != nil {
		m.tolerated.percentage, m.tolerated.hasPercentage = *n, true
		m.rec.ToleratedFailurePercentage = *n
	}

	switch {
	case m.intolerable():
		m.finish(m.exceeded())
	case m.started:
		m.fill()
	default:
		// The items are still being put into batches: start reads the limit.
	}

	return true
}
