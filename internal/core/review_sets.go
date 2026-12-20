package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/stilloo/jax/internal/store"
)

type ReviewRequestArgs struct {
	Ticket, SpecPath, Head string
	Round, PerFamily       int
	Lenses                 []string
}

func reviewSpecIdea(args ReviewRequestArgs) (string, error) {
	parts := strings.Split(args.SpecPath, "/")
	if args.Ticket != "" || path.Clean(args.SpecPath) != args.SpecPath || len(parts) < 4 || parts[0] != "docs" || parts[1] != "design" || parts[2] == "" || parts[2] == "." || parts[2] == ".." || strings.Contains(args.SpecPath, "\\") {
		return "", store.Rejected{Reason: "spec path must be under docs/design/<slug>/"}
	}
	return parts[2], nil
}

// PrepareReviewRequest fetches spec commits before the store write lock is held.
func (f Factory) PrepareReviewRequest(ctx context.Context, args ReviewRequestArgs) (ReviewRequestArgs, error) {
	if args.SpecPath == "" {
		return args, nil
	}
	if _, err := reviewSpecIdea(args); err != nil {
		return args, err
	}
	// A wildcard fetch succeeds when an idea branch is absent. Pruning removes
	// deleted branches so the local reachability check cannot use a stale ref.
	if _, err := repoGit(ctx, f.Store.RepoPath, "fetch", "--prune", "origin", "+refs/heads/jax/idea-*:refs/remotes/origin/jax/idea-*"); err != nil {
		return args, fmt.Errorf("fetch review commits: %w", err)
	}
	head, err := repoGit(ctx, f.Store.RepoPath, "rev-parse", "--verify", args.Head+"^{commit}")
	if err != nil {
		return args, err
	}
	args.Head = strings.TrimSpace(string(head))
	return args, nil
}

func reviewPermission(tx *store.Tx, actor Actor, command string, args PermissionArgs) error {
	ok, violation := Allowed(actor, command, args)
	if !ok {
		return store.Rejected{Reason: "not allowed for " + actor.Name}
	}
	if violation {
		return tx.Violation("human command")
	}
	return nil
}

func (f Factory) RequestReview(tx *store.Tx, actor Actor, args ReviewRequestArgs) (string, error) {
	resident, err := f.ResidentReviews(tx)
	if err != nil {
		return "", err
	}
	if !resident {
		return "", store.Rejected{Reason: "no reviewers configured"}
	}
	if err := reviewPermission(tx, actor, "review request", PermissionArgs{Source: args.SpecPath}); err != nil {
		return "", err
	}
	if args.Round < 1 || args.PerFamily < 1 || args.Head == "" {
		return "", store.Rejected{Reason: "round, per-family and head are required and must be positive"}
	}
	subject, idea := args.Ticket, ""
	var ticket, claim, version, base, specPath any
	if args.SpecPath != "" {
		var err error
		idea, err = reviewSpecIdea(args)
		if err != nil {
			return "", err
		}
		subject = "spec:" + idea
		specPath = args.SpecPath
		ref := "refs/remotes/origin/jax/idea-" + idea
		if _, err := repoGit(tx.Context(), f.Store.RepoPath, "merge-base", "--is-ancestor", "--", args.Head, ref); err != nil {
			return "", store.Rejected{Reason: "commit not pushed to jax/idea-" + idea}
		}
	} else {
		t, err := ReadTicket(tx, args.Ticket)
		if err != nil {
			return "", err
		}
		if t.Status != "done" || !t.DoneSHA.Valid || t.DoneSHA.String != args.Head {
			return "", store.Rejected{Reason: "head is not the ticket's completion"}
		}
		ticket, claim, version = args.Ticket, t.Claim, t.DoneSpec
		idea, err = ticketReviewIdea(tx, args.Ticket)
		if err != nil {
			return "", err
		}
		var sha string
		if err := tx.QueryRow("SELECT base_sha FROM assignment WHERE ticket=? AND claim=?", args.Ticket, t.Claim).Scan(&sha); err != nil {
			return "", err
		}
		base = sha
	}
	var id, head string
	var k int
	err = tx.QueryRow("SELECT id,head_sha,per_family FROM review_set WHERE subject=? AND claim IS ? AND round=? AND state<>'cancelled'", subject, claim, args.Round).Scan(&id, &head, &k)
	if err == nil {
		if head != args.Head || k != args.PerFamily {
			return "", store.Rejected{Reason: fmt.Sprintf("round %d of %s already requested as %s", args.Round, subject, id)}
		}
		return reviewSetIDs(tx, id)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	pool := map[string]int{}
	for _, a := range f.Config.Agents {
		if a.Role == "reviewer" {
			pool[a.Family]++
		}
	}
	families := make([]string, 0, len(pool))
	for family := range pool {
		families = append(families, family)
	}
	sort.Strings(families)
	err = tx.QueryRow(`INSERT INTO review_set(id,subject,idea,round,ticket,claim,head_sha,path,per_family,spec_version,base_sha,requested_by,requested_at) SELECT 'RS-'||(COALESCE(MAX(CAST(substr(id,4) AS INTEGER)),0)+1),?,?,?,?,?,?,?,?,?,?,?,? FROM review_set RETURNING id`, subject, idea, args.Round, ticket, claim, args.Head, specPath, args.PerFamily, version, base, actor.Name, tx.At()).Scan(&id)
	if err != nil {
		return "", err
	}
	for _, family := range families {
		for i := 0; i < args.PerFamily; i++ {
			var lens any
			if len(args.Lenses) > 0 {
				lens = args.Lenses[i%len(args.Lenses)]
			}
			if _, err := tx.Exec(`INSERT INTO review_request(id,set_id,family,lens) SELECT 'RV-'||(COALESCE(MAX(CAST(substr(id,4) AS INTEGER)),0)+1),?,?,? FROM review_request`, id, family, lens); err != nil {
				return "", err
			}
		}
	}
	return reviewSetIDs(tx, id)
}

func ticketReviewIdea(q SpecReader, ticket string) (string, error) {
	var epoch int
	if err := q.QueryRow("SELECT epoch FROM ticket WHERE id=?", ticket).Scan(&epoch); err != nil {
		return "", err
	}
	idea := fmt.Sprintf("v%d", epoch)
	err := q.QueryRow("SELECT COALESCE((SELECT value FROM kv WHERE key=?),?)", "spec_slug:"+idea, idea).Scan(&idea)
	return idea, err
}

func reviewSetIDs(tx *store.Tx, id string) (string, error) {
	ids := []string{id}
	rows, err := tx.Query("SELECT id FROM review_request WHERE set_id=? ORDER BY rowid", id)
	err = eachRow(rows, err, func() error {
		var request string
		if err := rows.Scan(&request); err != nil {
			return err
		}
		ids = append(ids, request)
		return nil
	})
	return strings.Join(ids, " "), err
}

func (f Factory) ShowReview(ctx context.Context, id string, out io.Writer) error {
	// Resolve either kind of review id to one complete view of its round.
	var set string
	err := f.Store.DB.QueryRowContext(ctx, "SELECT id FROM review_set WHERE id=? UNION ALL SELECT set_id FROM review_request WHERE id=?", id, id).Scan(&set)
	if errors.Is(err, sql.ErrNoRows) {
		return store.NotFound{What: id}
	}
	if err != nil {
		return err
	}
	var subject, idea, head, base, specPath, state string
	var round, k int
	var version, claim sql.NullInt64
	err = f.Store.DB.QueryRowContext(ctx, "SELECT subject,idea,round,head_sha,COALESCE(base_sha,''),spec_version,COALESCE(path,''),per_family,state,claim FROM review_set WHERE id=?", set).Scan(&subject, &idea, &round, &head, &base, &version, &specPath, &k, &state, &claim)
	if err != nil {
		return err
	}
	roundText := fmt.Sprint(round)
	if round == 0 {
		roundText += " (early, advisory)"
	}
	fmt.Fprintf(out, "%s subject: %s\nidea: %s\nround: %s\nhead: %s\nbase: %s\nticket claim: %s\nspec version: %v\npath: %s\nk: %d\nstate: %s\n", set, subject, idea, roundText, head, base, reviewNumber(claim), reviewNumber(version), specPath, k, state)
	rows, err := f.Store.DB.QueryContext(ctx, "SELECT id,family,COALESCE(lens,''),state,COALESCE(reviewer,''),review_claim,COALESCE(verdict,''),COALESCE(waive_reason,'') FROM review_request WHERE set_id=? ORDER BY rowid", set)
	return eachRow(rows, err, func() error {
		var request, family, lens, state, reviewer, verdict, reason string
		var claim int
		if err := rows.Scan(&request, &family, &lens, &state, &reviewer, &claim, &verdict, &reason); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s family=%s lens=%s state=%s reviewer=%s claim=%d\n", request, family, lens, state, reviewer, claim)
		if verdict != "" {
			fmt.Fprintln(out, verdict)
		}
		if reason != "" {
			fmt.Fprintln(out, "waive reason:", reason)
		}
		return nil
	})
}
func reviewNumber(v sql.NullInt64) string {
	if !v.Valid {
		return ""
	}
	return fmt.Sprint(v.Int64)
}

func validateVerdict(data []byte) error {
	var input struct {
		None    bool
		Finding []struct {
			Severity, Summary, Evidence, Where, Fix string
			TouchesSpec                             bool `toml:"touches_spec"`
		}
	}
	md, err := toml.Decode(string(data), &input)
	if err != nil {
		return store.Rejected{Reason: "invalid verdict: " + err.Error()}
	}
	reason := ""
	if len(md.Undecoded()) > 0 {
		reason = fmt.Sprintf("unknown keys: %v", md.Undecoded())
	} else if input.None && md.IsDefined("finding") || !input.None && (md.IsDefined("none") || len(input.Finding) == 0) {
		reason = "use either none = true or findings"
	} else {
		for _, finding := range input.Finding {
			if !slices.Contains([]string{"P0", "P1", "P2", "P3"}, finding.Severity) || strings.TrimSpace(finding.Summary) == "" || strings.TrimSpace(finding.Evidence) == "" {
				reason = "each finding needs severity P0–P3, summary and evidence"
				break
			}
		}
	}
	if reason != "" {
		return store.Rejected{Reason: "invalid verdict: " + reason}
	}
	return nil
}
func (f Factory) PostReview(tx *store.Tx, actor Actor, id string, claim int, data []byte) (string, error) {
	if err := reviewPermission(tx, actor, "review post", PermissionArgs{}); err != nil {
		return "", err
	}
	var set string
	var round int
	err := tx.QueryRow("SELECT r.set_id,s.round FROM review_request r JOIN review_set s ON s.id=r.set_id WHERE r.id=? AND r.reviewer=? AND r.review_claim=? AND r.state='assigned' AND s.state='open'", id, actor.Name, claim).Scan(&set, &round)
	if errors.Is(err, sql.ErrNoRows) {
		return "", store.Rejected{Reason: "not the current claim of " + id}
	}
	if err != nil {
		return "", err
	}
	if err := validateVerdict(data); err != nil {
		return "", err
	}
	if _, err := tx.Exec("UPDATE review_request SET state='posted',verdict=?,posted_at=? WHERE id=?", string(data), tx.At(), id); err != nil {
		return "", err
	}
	if round == 0 {
		return "applied", recordEarlyReview(tx, set, actor.Name, string(data))
	}
	return "applied", completeReviewSet(tx, set)
}
func completeReviewSet(tx *store.Tx, id string) error {
	var subject, requester string
	var round int
	err := tx.QueryRow(`UPDATE review_set SET state='complete' WHERE id=? AND state='open' AND NOT EXISTS(SELECT 1 FROM review_request WHERE set_id=? AND state NOT IN ('posted','waived')) AND EXISTS(SELECT 1 FROM review_request WHERE set_id=? AND state='posted') RETURNING subject,round,requested_by`, id, id, id).Scan(&subject, &round, &requester)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return tx.Outbox(requester, fmt.Sprintf("review round %d of %s complete: %s", round, subject, id), "", "")
}
func (f Factory) WaiveReview(tx *store.Tx, actor Actor, id, family, reason string) (string, error) {
	if err := reviewPermission(tx, actor, "review waive", PermissionArgs{}); err != nil {
		return "", err
	}
	if strings.TrimSpace(reason) == "" {
		return "", store.Rejected{Reason: "waiver needs a reason"}
	}
	var early bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM review_set WHERE id=? AND round=0)", id).Scan(&early); err != nil {
		return "", err
	}
	if early {
		return "", store.Rejected{Reason: id + " is an early review; cancel it with jax review cancel"}
	}
	var valid bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM review_set s JOIN review_request r ON s.id=r.set_id WHERE s.id=? AND s.state='open' AND r.family=?)", id, family).Scan(&valid); err != nil {
		return "", err
	}
	if !valid {
		return "", store.Rejected{Reason: "no open family in " + id}
	}
	if err := deleteReviewAssignments(tx, id, family); err != nil {
		return "", err
	}
	if _, err := tx.Exec("UPDATE review_request SET state='waived',waive_reason=? WHERE set_id=? AND family=? AND state IN ('queued','assigned')", reason, id, family); err != nil {
		return "", err
	}
	return "applied", completeReviewSet(tx, id)
}
func (f Factory) CancelReview(tx *store.Tx, actor Actor, id string) (string, error) {
	var subject, requester, state string
	err := tx.QueryRow("SELECT subject,requested_by,state FROM review_set WHERE id=?", id).Scan(&subject, &requester, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", store.NotFound{What: id}
	}
	if err != nil {
		return "", err
	}
	if err := reviewPermission(tx, actor, "review cancel", PermissionArgs{Owner: requester, Source: subject}); err != nil {
		return "", err
	}
	if state != "open" && state != "complete" {
		return "", store.Rejected{Reason: "set is not unrecorded: " + id}
	}
	return "applied", cancelReviewSet(tx, id, "cancelled by "+actor.Name)
}
func deleteReviewAssignments(tx *store.Tx, id, family string) error {
	_, err := tx.Exec(`DELETE FROM outbox WHERE delivered_at IS NULL AND EXISTS(SELECT 1 FROM review_request r WHERE r.set_id=? AND (?='' OR r.family=?) AND outbox.text GLOB 'review '||r.id||' claim * assigned; run jax whoami')`, id, family, family)
	return err
}
func cancelReviewSet(tx *store.Tx, id, reason string) error {
	var subject, requester string
	var round int
	err := tx.QueryRow("UPDATE review_set SET state='cancelled' WHERE id=? AND state IN ('open','complete') RETURNING subject,round,requested_by", id).Scan(&subject, &round, &requester)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := deleteReviewAssignments(tx, id, ""); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE review_request SET state='cancelled' WHERE set_id=?", id); err != nil {
		return err
	}
	if err := tx.Log("review cancelled", "applied", id+": "+reason); err != nil {
		return err
	}
	if round == 0 {
		return tx.Outbox(requester, fmt.Sprintf("early review of %s cancelled: %s", subject, id), "", "")
	}
	return tx.Outbox(requester, fmt.Sprintf("review round %d of %s cancelled: %s", round, subject, id), "", "")
}
func cancelTicketSets(tx *store.Tx, ticket, reason string) error {
	return cancelSubjectSets(tx, "ticket", ticket, reason)
}
func cancelSubjectSets(tx *store.Tx, column, subject, reason string) error {
	rows, err := tx.Query("SELECT id FROM review_set WHERE "+column+"=? AND state IN ('open','complete') ORDER BY rowid", subject)
	var ids []string
	if err := eachRow(rows, err, func() error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}); err != nil {
		return err
	}
	for _, id := range ids {
		if err := cancelReviewSet(tx, id, reason); err != nil {
			return err
		}
	}
	return nil
}
func checkReviewSet(tx *store.Tx, ticket string, claim, round int, head string, families []string, replay bool) (string, error) {
	var id, state string
	err := tx.QueryRow("SELECT id,state FROM review_set WHERE ticket=? AND claim=? AND round=? AND round>0 AND head_sha=? AND state IN ('complete','recorded')", ticket, claim, round, head).Scan(&id, &state)
	if errors.Is(err, sql.ErrNoRows) || err == nil && state == "recorded" && !replay {
		return "", store.Rejected{Reason: fmt.Sprintf("round %d of %s has no complete set", round, ticket)}
	}
	if err != nil {
		return "", err
	}
	var posted []string
	rows, err := tx.Query("SELECT DISTINCT family FROM review_request WHERE set_id=? AND state='posted' ORDER BY family", id)
	if err := eachRow(rows, err, func() error {
		var family string
		if err := rows.Scan(&family); err != nil {
			return err
		}
		posted = append(posted, family)
		return nil
	}); err != nil {
		return "", err
	}
	supplied := slices.Clone(families)
	sort.Strings(supplied)
	supplied = slices.Compact(supplied)
	if !slices.Equal(posted, supplied) {
		return "", store.Rejected{Reason: "families do not match " + id}
	}
	return id, nil
}
