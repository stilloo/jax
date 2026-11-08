package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stilloo/jax/internal/store"
)

func TestProposalReopensAnsweredDecisions(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "done", "worker-1")
	addSpecTicket(t, s, "T-2", "merged", "worker-2")
	_, err := s.DB.Exec(`INSERT INTO item(id,kind,ticket,body,spec_version,state,answer,seen_at,pushed_at,created_at,created_by) VALUES
 ('N-1','question','T-1','one',1,'answered','yes','old','old','old','worker-1'),('N-2','blocked','T-2','two',1,'answered','go','old','old','old','worker-2'),('N-3','over_time','T-1','closed',1,'answered','ok',NULL,NULL,'old','human'),('N-4','question','T-1','open',1,'open',NULL,NULL,NULL,'old','worker-1')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"missing", "N-3", "N-4"} {
		specWrite(t, s, func(tx *store.Tx) (string, error) {
			return spec.Propose(tx, "why", []string{"T-1"}, amendment, ProposalArgs{Reopens: []string{id}})
		}, 3)
	}
	id := specWrite(t, s, func(tx *store.Tx) (string, error) {
		return spec.Propose(tx, "why", []string{"T-1"}, amendment, ProposalArgs{Reopens: []string{"N-1", "N-2"}})
	}, 0).Result
	body := specValue(t, s.DB, "SELECT body FROM item WHERE id=?", id)
	if !strings.Contains(body, "tickets: T-1\nreopens: N-1,N-2\n\n") {
		t.Fatal(body)
	}
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id) }, 0)
	if got := specValue(t, s.DB, "SELECT count(*) FROM item WHERE id IN('N-1','N-2') AND state='open' AND seen_at IS NULL AND pushed_at IS NULL"); got != "2" {
		t.Fatal(got)
	}
	if got := specValue(t, s.DB, "SELECT status FROM ticket WHERE id='T-1'"); got != "needs_user" {
		t.Fatal(got)
	}
	if got := specValue(t, s.DB, "SELECT status FROM ticket WHERE id='T-2'"); got != "merged" {
		t.Fatal(got)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM outbox WHERE agent='worker-1' AND text='T-1 waiting on N-1, stop that thread' AND ticket IS NULL"); got != "1" {
		t.Fatal(got)
	}
}
func TestClarificationAcceptanceAcknowledgmentAndReverse(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(map[bool]string{false: "ack", true: "reverse"}[reject], func(t *testing.T) {
			s, spec := specFixture(t)
			freezeSpec(t, s, spec)
			addSpecTicket(t, s, "T-1", "assigned", "worker-1")
			plain := proposeSpec(t, s, spec, "plain", []string{"T-1"}, amendment)
			specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, plain, Actor{"dispatcher", "dispatcher"}) }, 3)
			id := specWrite(t, s, func(tx *store.Tx) (string, error) {
				return spec.Propose(tx, "clarify why", []string{"T-1"}, amendment, ProposalArgs{Clarify: true})
			}, 0).Result
			specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id, Actor{"dispatcher", "dispatcher"}) }, 0)
			clarified := specValue(t, s.DB, "SELECT id FROM item WHERE kind='clarified'")
			if got := specValue(t, s.DB, "SELECT body||'/'||spec_version||'/'||COALESCE(ticket,'none') FROM item WHERE id=?", clarified); got != "clarify why/2/none" {
				t.Fatal(got)
			}
			f := Factory{Store: s}
			specWrite(t, s, func(tx *store.Tx) (string, error) {
				return f.Answer(tx, Actor{"dispatcher", "dispatcher"}, clarified, "ok", "", "")
			}, 3)
			if reject {
				specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Reject(tx, clarified, "not just clarification") }, 0)
				if got := specValue(t, s.DB, "SELECT text FROM spec WHERE version=3"); got != originalSpec {
					t.Fatal(got)
				}
				if got := specValue(t, s.DB, "SELECT affects FROM spec WHERE version=3"); got != "[\"T-1\"]" {
					t.Fatal(got)
				}
				if got := specValue(t, s.DB, "SELECT state FROM item WHERE id=?", clarified); got != "rejected" {
					t.Fatal(got)
				}
			} else {
				specWrite(t, s, func(tx *store.Tx) (string, error) {
					return f.Answer(tx, Actor{"human", "human"}, clarified, "ok", "", "")
				}, 0)
				if got := specValue(t, s.DB, "SELECT state FROM item WHERE id=?", clarified); got != "closed" {
					t.Fatal(got)
				}
			}
		})
	}
}
func TestConflictingClarificationReverseWritesNothing(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "assigned", "worker-1")
	id := specWrite(t, s, func(tx *store.Tx) (string, error) {
		return spec.Propose(tx, "why", []string{"T-1"}, amendment, ProposalArgs{Clarify: true})
	}, 0).Result
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id, Actor{"dispatcher", "dispatcher"}) }, 0)
	clarified := specValue(t, s.DB, "SELECT id FROM item WHERE kind='clarified'")
	patch := strings.Replace(amendment, "Original", "Amended", -1)
	patch = strings.Replace(patch, "+[S-1] Amended", "+[S-1] Further", 1)
	patch = strings.Replace(patch, "-[R-1] Amended decision", "-[R-2] New decision", 1)
	later := proposeSpec(t, s, spec, "later", []string{"T-1"}, patch)
	specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Accept(tx, later) }, 0)
	before := domainSnapshot(t, s)
	text := specValue(t, s.DB, "SELECT text FROM spec ORDER BY version DESC LIMIT 1")
	r := specWrite(t, s, func(tx *store.Tx) (string, error) { return spec.Reject(tx, clarified, "veto") }, 3)
	if r.Result != "rejected:clarification cannot be reverted: propose a change" {
		t.Fatal(r)
	}
	if before != domainSnapshot(t, s) || specValue(t, s.DB, "SELECT text FROM spec ORDER BY version DESC LIMIT 1") != text {
		t.Fatal("failed reverse changed state")
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "v4.md")); !os.IsNotExist(err) {
		t.Fatal("failed reverse published a version", err)
	}
}

func TestClarificationFailureDoesNotPublishVersion(t *testing.T) {
	s, spec := specFixture(t)
	freezeSpec(t, s, spec)
	addSpecTicket(t, s, "T-1", "assigned", "worker-1")
	id := specWrite(t, s, func(tx *store.Tx) (string, error) {
		return spec.Propose(tx, "why", []string{"T-1"}, amendment, ProposalArgs{Clarify: true})
	}, 0).Result
	if _, err := s.DB.Exec("CREATE TRIGGER fail_clarified BEFORE INSERT ON item WHEN NEW.kind='clarified' BEGIN SELECT RAISE(ABORT,'clarified failure');END"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Write(context.Background(), store.Request{Actor: "dispatcher", Command: "spec accept"}, func(tx *store.Tx) (string, error) { return spec.Accept(tx, id, Actor{"dispatcher", "dispatcher"}) })
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 1811 {
		t.Fatal(err)
	}
	if got := specValue(t, s.DB, "SELECT count(*) FROM spec"); got != "1" {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "v2.md")); !os.IsNotExist(err) {
		t.Fatal("failed transaction published version", err)
	}
}
