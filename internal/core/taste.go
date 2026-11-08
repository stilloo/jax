package core

import (
	"database/sql"
	"errors"
	"regexp"
	"strconv"

	"github.com/stilloo/jax/internal/store"
)

var ruleName = regexp.MustCompile(`^T[1-9][0-9]*$`)

func (f Factory) Taste(tx *store.Tx, actor Actor, op, line, rule string) (string, error) {
	if ok, _ := Allowed(actor, "taste "+op, PermissionArgs{}); !ok {
		return "", store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	if !ruleName.MatchString(rule) {
		return "", store.Rejected{Reason: "invalid taste rule: " + rule}
	}
	var id int
	var fork string
	var existing sql.NullString
	if op == "promote" {
		n, err := strconv.Atoi(line)
		if err != nil || n <= 0 {
			return "", store.Rejected{Reason: "invalid taste line"}
		}
		err = tx.QueryRow("SELECT id,fork,rule FROM taste WHERE id=?", n).Scan(&id, &fork, &existing)
		if errors.Is(err, sql.ErrNoRows) {
			return "", store.Rejected{Reason: "taste line does not exist"}
		}
		if err != nil {
			return "", err
		}
		if existing.String == rule {
			return "no-op", nil
		}
		if existing.Valid {
			return "", store.Rejected{Reason: "taste line already has a rule"}
		}
		var used int
		if err := tx.QueryRow("SELECT (SELECT count(*) FROM taste WHERE rule=?)+(SELECT count(*) FROM log WHERE kind='taste' AND result IN('promoted','struck') AND substr(detail,1,length(?)+1)=?||' ')", rule, rule, rule).Scan(&used); err != nil {
			return "", err
		}
		if used > 0 {
			return "", store.Rejected{Reason: "taste rule was already used"}
		}
		if _, err := tx.Exec("UPDATE taste SET rule=? WHERE id=?", rule, id); err != nil {
			return "", err
		}
		return "applied", tx.Log("taste", "promoted", rule+" "+fork)
	}
	err := tx.QueryRow("SELECT id,fork FROM taste WHERE rule=?", rule).Scan(&id, &fork)
	if errors.Is(err, sql.ErrNoRows) {
		var struck int
		if err := tx.QueryRow("SELECT count(*) FROM log WHERE kind='taste' AND result='struck' AND substr(detail,1,length(?)+1)=?||' '", rule, rule).Scan(&struck); err != nil {
			return "", err
		}
		if struck > 0 {
			return "no-op", nil
		}
		return "", store.Rejected{Reason: "taste rule does not exist"}
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec("UPDATE taste SET rule=NULL WHERE id=?", id); err != nil {
		return "", err
	}
	return "applied", tx.Log("taste", "struck", rule+" "+fork)
}
