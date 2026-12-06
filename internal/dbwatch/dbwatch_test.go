package dbwatch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeDB struct {
	mu        sync.Mutex
	pingErr   error
	spendErr  error
	migrated  int
	gotFrom   time.Time
	gotUntil  time.Time
	spend     map[string]int64
	spendCall int
}

func (f *fakeDB) Ping(ctx context.Context) error { f.mu.Lock(); defer f.mu.Unlock(); return f.pingErr }
func (f *fakeDB) Migrate(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.migrated++
	return nil
}
func (f *fakeDB) SpendBetween(ctx context.Context, from, until time.Time) (map[string]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spendCall++
	f.gotFrom, f.gotUntil = from, until
	return f.spend, f.spendErr
}
func (f *fakeDB) set(ping error) { f.mu.Lock(); f.pingErr = ping; f.mu.Unlock() }

type fakeBudget struct {
	today    time.Time
	restored []map[string]int64
}

func (b *fakeBudget) TodayStart() time.Time { return b.today }
func (b *fakeBudget) Restore(m map[string]int64) {
	b.restored = append(b.restored, m)
}

var started = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func newWatcher(db *fakeDB, b *fakeBudget) *Watcher {
	return New(db, b, Options{Started: started, Retry: time.Millisecond, MaxRetry: 4 * time.Millisecond, Healthy: time.Millisecond})
}

func TestHealthyStartMigratesAndRestoresOnceUpToStartTime(t *testing.T) {
	db := &fakeDB{spend: map[string]int64{"p": 5}}
	b := &fakeBudget{today: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)}
	w := newWatcher(db, b)
	for i := 0; i < 3; i++ {
		if err := w.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if db.migrated != 1 || len(b.restored) != 1 || b.restored[0]["p"] != 5 {
		t.Fatalf("migrated %d, restored %v: each must happen exactly once", db.migrated, b.restored)
	}
	if !db.gotFrom.Equal(b.today) || !db.gotUntil.Equal(started) {
		t.Fatalf("restore window %v to %v: it must end at process start so memory is not double counted", db.gotFrom, db.gotUntil)
	}
	if !w.Up() || !w.Ready() || w.Outages() != 0 {
		t.Fatal("should be up and ready")
	}
}

func TestStartsWithDatabaseDownThenRecovers(t *testing.T) {
	db := &fakeDB{pingErr: errors.New("connection refused"), spend: map[string]int64{"p": 9}}
	b := &fakeBudget{}
	w := newWatcher(db, b)
	if err := w.Step(context.Background()); err == nil || w.Up() || w.Ready() {
		t.Fatal("a down database must report down")
	}
	if db.migrated != 0 || len(b.restored) != 0 {
		t.Fatal("nothing may run while the database is down")
	}
	if w.Outages() != 0 {
		t.Fatal("a database that was never up is not an outage")
	}
	db.set(nil)
	if err := w.Step(context.Background()); err != nil || !w.Up() || !w.Ready() {
		t.Fatalf("must recover: %v", err)
	}
	if db.migrated != 1 || len(b.restored) != 1 || b.restored[0]["p"] != 9 {
		t.Fatalf("migrated %d restored %v", db.migrated, b.restored)
	}
}

func TestOutageAfterWorkingIsCountedOnceAndNotRestoredAgain(t *testing.T) {
	db := &fakeDB{}
	b := &fakeBudget{}
	w := newWatcher(db, b)
	_ = w.Step(context.Background())
	db.set(errors.New("gone"))
	for i := 0; i < 5; i++ {
		_ = w.Step(context.Background())
	}
	if w.Outages() != 1 || w.Up() {
		t.Fatalf("outages %d up %v: one outage, however long", w.Outages(), w.Up())
	}
	db.set(nil)
	_ = w.Step(context.Background())
	if !w.Up() || len(b.restored) != 1 || db.migrated != 1 {
		t.Fatal("recovery must not re-run setup or restore spend a second time")
	}
}

func TestFailedRestoreIsRetried(t *testing.T) {
	db := &fakeDB{spendErr: errors.New("timeout")}
	b := &fakeBudget{}
	w := newWatcher(db, b)
	if err := w.Step(context.Background()); err == nil || w.Ready() {
		t.Fatal("a failed restore must leave the watcher not ready")
	}
	db.mu.Lock()
	db.spendErr = nil
	db.mu.Unlock()
	if err := w.Step(context.Background()); err != nil || !w.Ready() || len(b.restored) != 1 {
		t.Fatalf("restore must be retried: %v %v", err, b.restored)
	}
	if db.migrated != 1 {
		t.Fatal("migration must not repeat")
	}
}

func TestRunRecoversAndStopsWithContext(t *testing.T) {
	db := &fakeDB{pingErr: errors.New("down")}
	b := &fakeBudget{}
	w := newWatcher(db, b)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	time.Sleep(20 * time.Millisecond)
	db.set(nil)
	deadline := time.Now().Add(2 * time.Second)
	for !(w.Up() && w.Ready()) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if !w.Up() {
		t.Fatal("Run never noticed the database came back")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}
