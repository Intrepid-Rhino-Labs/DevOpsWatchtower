// Package power tells the agent when the machine is about to sleep and when it wakes. Only macOS has
// it: a Linux server does not sleep, and a laptop's agent should say goodbye before its lid closes, so
// the collector shows it asleep rather than alarming on its silence.
package power

import "context"

// Handler is what Watch calls. Sleep runs before the machine sleeps, and sleep waits for it to return
// (macOS allows 30 s); Wake runs after the machine wakes, or when a sleep it was told of is called off.
type Handler struct {
	Sleep func(ctx context.Context)
	Wake  func()
}
