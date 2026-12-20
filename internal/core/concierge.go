package core

import "github.com/stilloo/jax/internal/store"

func (c Config) concierge() string {
	for _, a := range c.Agents {
		if a.Role == "concierge" {
			return a.Name
		}
	}
	return ""
}

func RefuseConcierge(actor Actor) error {
	if actor.Role == "concierge" {
		return store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	return nil
}
