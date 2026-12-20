// Package roles embeds the shipped instructions for factory agents.
package roles

import "embed"

//go:embed concierge.md worker.md dispatcher.md architect.md reviewer.md scheduler.md previous
var Files embed.FS
