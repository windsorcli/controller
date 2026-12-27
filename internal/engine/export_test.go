package engine

// HoldEveryPlan makes the engine hold each good plan. No rule holds a run yet,
// and the tests need a held one.
func (e *Engine) HoldEveryPlan() {
	e.judge = func(evidence) verdict {
		return verdict{holds: []Hold{{Reason: HoldTooManyChanges, Message: "the test holds every plan"}}}
	}
}
