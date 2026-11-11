package core

import (
	"fmt"

	"github.com/stilloo/jax/internal/store"
)

type AskArgs struct {
	Urgent  bool
	Options []string
}

// Ask records an architect's question to the human. It has no ticket; the
// dispatcher gets first look at it like any open item.
func (f Factory) Ask(tx *store.Tx, actor Actor, question string, args AskArgs) (string, error) {
	if actor.Role != "architect" {
		return "", store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	return addItem(tx, "question", "", questionBody(question, args.Options), args.Urgent)
}

// questionBody appends the suggested answers as a numbered list.
func questionBody(question string, options []string) string {
	for i, option := range options {
		question += fmt.Sprintf("\n%d. %s", i+1, option)
	}
	return question
}
