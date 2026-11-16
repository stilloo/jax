package core

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const defaultBranchPattern = "jax/{ticket}-c{claim}"

func resolveBranch(pattern, ticket string, claim int) string {
	if pattern == "" {
		pattern = defaultBranchPattern
	}
	name := strings.NewReplacer("{ticket}", ticket, "{claim}", fmt.Sprint(claim)).Replace(pattern)
	if !strings.Contains(pattern, "{claim}") && claim > 1 {
		name += fmt.Sprintf("-c%d", claim)
	}
	return name
}

func branchKey(ticket string, claim int) string { return fmt.Sprintf("branch:%s/c%d", ticket, claim) }

// TicketBranch uses the name saved when the worktree was created. Older
// assignments retain their original naming even after the config changes.
func (f Factory) TicketBranch(q SpecReader, ticket string, claim int) (string, error) {
	var name string
	err := q.QueryRow("SELECT value FROM kv WHERE key=?", branchKey(ticket, claim)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return resolveBranch(defaultBranchPattern, ticket, claim), nil
	}
	return name, err
}
