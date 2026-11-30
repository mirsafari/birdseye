package birdseye

import (
	"context"
	"fmt"
)

// work counts one stage's work against the stage's bound, and looks at
// the context every workCheckEvery units of it, so that a stage whose
// work grows with what hostile tiles hold stops at its bound with
// ErrTooComplex, or at the context's end with its error, whichever is
// first.
type work struct {
	ctx    context.Context
	limit  int
	what   string // what a unit is, for the error: "footprint points to order"
	done   int
	looked int
}

// workCheckEvery is how much work goes between two looks at the context:
// some tens of microseconds of any stage's.
const workCheckEvery = 1 << 14

// add counts n more units of work, before they are done.
func (w *work) add(n int) error {
	if w.done += n; w.done > w.limit {
		return fmt.Errorf("%w: more than %d %s", ErrTooComplex, w.limit, w.what)
	}
	if w.done-w.looked >= workCheckEvery {
		w.looked = w.done
		return w.ctx.Err()
	}
	return nil
}
