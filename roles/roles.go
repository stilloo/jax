// Package roles embeds the shipped instructions for factory agents.
package roles

import "embed"

//go:embed worker.md dispatcher.md
var Files embed.FS
