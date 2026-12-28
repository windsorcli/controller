package engine

// HoldEveryPlan makes the engine hold each good plan, for the tests that need a
// held run and no rule in particular.
func (e *Engine) HoldEveryPlan() {
	e.judge = func(evidence) verdict {
		return verdict{holds: []Hold{{Reason: HoldTooManyChanges, Message: "the test holds every plan"}}}
	}
}
