package agyagent

// promptPlan is what one turn sends to agy.
type promptPlan struct {
	// session is the agy session to resume with session/resume; "" starts a
	// new agy session.
	session string
	// prompt is this turn's text: only what came after the last Antigravity
	// turn when resuming, otherwise full.
	prompt string
	// full is the whole transcript with the Unreal block. It starts a new agy
	// session when the Session has no Antigravity history, and again when agy
	// no longer has the session it was given.
	full string
}
