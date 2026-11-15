// Package roles embeds the shipped instructions for factory agents.
package roles

import "embed"

//go:embed worker.md dispatcher.md architect.md reviewer.md previous
var Files embed.FS
