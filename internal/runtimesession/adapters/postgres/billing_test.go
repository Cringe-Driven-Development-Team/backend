package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	D "github.com/go-park-mail-ru/2026_2_Cringe_Driven_Development/internal/runtimesession/domain"
)

// TestBillingQuotaStopsAndRejects проверяет дедлайн, устойчивость к повтору и проверку запуска.
func TestBillingQuotaStopsAndRejects(t *testing.T) {
	s, db, owner, notebook := integrationStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = AddPaidPeriod(ctx, tx, owner, "lite", now.Add(-3*24*time.Hour), now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	v := newSession(owner, notebook)
	if _, err = s.Start(ctx, v); err != nil {
		t.Fatal(err)
	}
	started := now.Add(-21 * time.Hour)
	if _, err = db.Exec(ctx, "UPDATE workspace.runtime_usage SET started_at=$2,ready_at=$2 WHERE session_id=$1", v.ID, started); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "quota")
	if err != nil {
		t.Fatal(err)
	}
	if stopped, quotaErr := s.EnforceQuota(ctx, l); !stopped || quotaErr != nil {
		t.Fatalf("stopped=%v err=%v", stopped, quotaErr)
	}
	if _, err = s.EnforceQuota(ctx, l); !errors.Is(err, D.ErrLeaseLost) {
		t.Fatalf("stale worker: %v", err)
	}
	l, err = s.Claim(ctx, "cleanup")
	if err != nil {
		t.Fatal(err)
	}
	if l.Session.State != D.Stopping || l.Session.Reason != D.QuotaExhausted {
		t.Fatalf("unexpected state: %+v", l.Session)
	}
	finished := l.Session
	finished.State, finished.Stage = D.Stopped, "stopped"
	if err = s.Save(ctx, l, finished); err != nil {
		t.Fatal(err)
	}
	got, err := s.Usage(ctx, owner, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 1 || got.Rows[0].Reason != D.QuotaExhausted || got.Rows[0].Billed(got.Period.Start, got.Period.End, got.AsOf) != 20*time.Hour {
		t.Fatalf("unstable quota interval: %+v", got)
	}
	if _, err = s.Start(ctx, newSession(owner, notebook)); !errors.Is(err, D.ErrQuotaExhausted) {
		t.Fatalf("new start: %v", err)
	}
	if prior, err := s.Start(ctx, v); err != nil || prior.ID != v.ID {
		t.Fatalf("retry: %v %v", prior.ID, err)
	}
}

// TestBillingCrossesPeriod проверяет, что точная граница обновления открывает новую квоту.
func TestBillingCrossesPeriod(t *testing.T) {
	s, db, owner, notebook := integrationStore(t)
	ctx := context.Background()
	boundary := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)
	ready := boundary.Add(-20 * time.Hour)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = AddPaidPeriod(ctx, tx, owner, "lite", ready, boundary); err != nil {
		t.Fatal(err)
	}
	if err = AddPaidPeriod(ctx, tx, owner, "pro", boundary, boundary.AddDate(0, 1, 0)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	v := newSession(owner, notebook)
	if _, err = s.Start(ctx, v); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, "UPDATE workspace.runtime_usage SET started_at=$2,ready_at=$2 WHERE session_id=$1", v.ID, ready); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "renewed")
	if err != nil {
		t.Fatal(err)
	}
	if stopped, quotaErr := s.EnforceQuota(ctx, l); stopped || quotaErr != nil {
		t.Fatalf("renewal: stopped=%v err=%v", stopped, quotaErr)
	}
	snapshot, err := s.Usage(ctx, owner, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Period.Plan != "pro" || len(snapshot.Rows) != 1 {
		t.Fatalf("snapshot: %+v", snapshot)
	}
	used := snapshot.Rows[0].Billed(snapshot.Period.Start, snapshot.Period.End, snapshot.AsOf)
	if used != snapshot.AsOf.Sub(boundary) {
		t.Fatalf("current usage: %v", used)
	}
	old := snapshot.Rows[0].Billed(ready, boundary, snapshot.AsOf)
	if old != 20*time.Hour {
		t.Fatalf("previous usage: %v", old)
	}
}

// TestBillingFailedProvisioningDoesNotCharge проверяет RECONNECTING до первого READY и историю после удаления.
func TestBillingFailedProvisioningDoesNotCharge(t *testing.T) {
	s, _, owner, notebook := integrationStore(t)
	ctx := context.Background()
	v := newSession(owner, notebook)
	v.State, v.Stage = D.Provisioning, "queued"
	if _, err := s.Start(ctx, v); err != nil {
		t.Fatal(err)
	}
	lease, err := s.Claim(ctx, "startup")
	if err != nil {
		t.Fatal(err)
	}
	v.State, v.Stage = D.Reconnecting, "reconnecting"
	v.NextCheck = time.Now().Add(-time.Second)
	if err = s.Save(ctx, lease, v); err != nil {
		t.Fatal(err)
	}
	lease, err = s.Claim(ctx, "recovery")
	if err != nil {
		t.Fatal(err)
	}
	v.State, v.Stage, v.Reason = D.Failed, "failed", "startup_timeout"
	if err = s.Save(ctx, lease, v); err != nil {
		t.Fatal(err)
	}
	if err = s.notebooks.DeleteNotebook(ctx, notebook, owner); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Usage(ctx, owner, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Rows) != 1 {
		t.Fatalf("history: %+v", snapshot)
	}
	row := snapshot.Rows[0]
	if row.Accessible || row.Ready != nil || row.End == nil || row.Reason != "startup_timeout" ||
		row.Billed(snapshot.Period.Start, snapshot.Period.End, snapshot.AsOf) != 0 {
		t.Fatalf("failed startup: %+v", row)
	}
}
