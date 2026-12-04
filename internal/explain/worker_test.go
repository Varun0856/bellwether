package explain

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/events"
	"github.com/Varun0856/bellwether/internal/guard"
	"github.com/Varun0856/bellwether/internal/store"
)

type fakeStore struct {
	mu         sync.Mutex
	incidents  []store.Incident
	postmortem map[int64]string
	evs        []events.Event
	insertErr  error
	queryErr   error
	queriedAt  time.Time
	gotProject string
	gotRunID   string
	gotSince   time.Time
}

func (f *fakeStore) InsertIncident(ctx context.Context, inc store.Incident) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.insertErr != nil {
		return 0, f.insertErr
	}
	f.incidents = append(f.incidents, inc)
	return int64(len(f.incidents)), nil
}

func (f *fakeStore) RecentEvents(ctx context.Context, project, runID string, since time.Time, limit int) ([]events.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queriedAt = time.Now()
	f.gotProject, f.gotRunID, f.gotSince = project, runID, since
	return f.evs, f.queryErr
}

func (f *fakeStore) SetPostmortem(ctx context.Context, id int64, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.postmortem == nil {
		f.postmortem = map[int64]string{}
	}
	f.postmortem[id] = text
	return nil
}

type fakeAuthor struct {
	mu     sync.Mutex
	system string
	user   string
	calls  int
	reply  string
	err    error
	block  chan struct{}
}

func (a *fakeAuthor) Complete(ctx context.Context, system, user string) (string, error) {
	if a.block != nil {
		<-a.block
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	a.system, a.user = system, user
	return a.reply, a.err
}

type posted struct {
	mu   sync.Mutex
	incs []guard.Incident
	text []string
}

func (p *posted) post(inc guard.Incident, text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.incs = append(p.incs, inc)
	p.text = append(p.text, text)
	return true
}

var at = time.Date(2026, 12, 4, 10, 30, 0, 0, time.UTC)

func loopIncident() guard.Incident {
	return guard.Incident{Reason: guard.ReasonLoop, Project: "p", Key: "p/r1",
		Detail: "10 identical calls in a row (gpt-4o-mini); blocked for 5m0s", Time: at}
}

func someEvents() []events.Event {
	var evs []events.Event
	for i := 0; i < 10; i++ {
		evs = append(evs, events.Event{
			ID: "e", Time: at.Add(time.Duration(i-10) * time.Second), Project: "p", Model: "gpt-4o-mini",
			Status: 200, Input: 1000, Output: 500, UsageKnown: true, CostMicros: 450, CostKnown: true, RunID: "r1",
		})
	}
	return evs
}

func run(t *testing.T, w *Worker, incs ...guard.Incident) {
	t.Helper()
	w.Start()
	for _, inc := range incs {
		if !w.Submit(inc) {
			t.Fatal("Submit rejected")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.Close(ctx)
}

func TestFullPipeline(t *testing.T) {
	st := &fakeStore{evs: someEvents()}
	au := &fakeAuthor{reply: "*What happened* a loop."}
	po := &posted{}
	w := New(st, au, po.post, Options{Delay: -1}, nil)
	run(t, w, loopIncident())

	if len(st.incidents) != 1 || st.incidents[0].Reason != "loop_detected" || st.incidents[0].RunKey != "p/r1" {
		t.Fatalf("incident not saved: %+v", st.incidents)
	}
	if st.gotProject != "p" || st.gotRunID != "r1" || !st.gotSince.Equal(at.Add(-time.Hour)) {
		t.Fatalf("events queried for project=%q run=%q since=%s", st.gotProject, st.gotRunID, st.gotSince)
	}
	for _, want := range []string{"Longest streak of identical calls: 10 in a row", "Run: r1", "gpt-4o-mini"} {
		if !strings.Contains(au.user, want) {
			t.Errorf("prompt missing %q:\n%s", want, au.user)
		}
	}
	if st.postmortem[1] != "*What happened* a loop." {
		t.Fatalf("postmortem not stored: %v", st.postmortem)
	}
	if len(po.text) != 1 || po.text[0] != "*What happened* a loop." || po.incs[0].Project != "p" {
		t.Fatalf("postmortem not posted: %+v", po)
	}
	if w.Processed() != 1 || w.Postmortems() != 1 || w.Failed() != 0 {
		t.Fatalf("processed=%d postmortems=%d failed=%d", w.Processed(), w.Postmortems(), w.Failed())
	}
}

func TestBudgetIncidentCoversWholeProjectSinceMidnight(t *testing.T) {
	st := &fakeStore{evs: someEvents()}
	w := New(st, &fakeAuthor{reply: "x"}, nil, Options{Delay: -1}, nil)
	run(t, w, guard.Incident{Reason: guard.ReasonBudget, Project: "p", Key: "p/r9", Detail: "spent", Time: at})

	if st.gotRunID != "" || !st.gotSince.Equal(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("budget scope: run=%q since=%s", st.gotRunID, st.gotSince)
	}
}

func TestKeyWithoutRunMeansWholeProject(t *testing.T) {
	st := &fakeStore{evs: someEvents()}
	w := New(st, &fakeAuthor{reply: "x"}, nil, Options{Delay: -1}, nil)
	inc := loopIncident()
	inc.Key = "p" // the agent sent no run id
	run(t, w, inc)
	if st.gotRunID != "" {
		t.Fatalf("run id = %q, want empty", st.gotRunID)
	}
}

func TestAuthorFailureStillSavesIncident(t *testing.T) {
	st := &fakeStore{evs: someEvents()}
	po := &posted{}
	w := New(st, &fakeAuthor{err: errors.New("model down")}, po.post, Options{Delay: -1}, nil)
	run(t, w, loopIncident())

	if len(st.incidents) != 1 || len(st.postmortem) != 0 || len(po.text) != 0 {
		t.Fatalf("incidents=%d postmortems=%d posted=%d", len(st.incidents), len(st.postmortem), len(po.text))
	}
	if w.Failed() != 1 || w.Postmortems() != 0 {
		t.Fatalf("failed=%d postmortems=%d", w.Failed(), w.Postmortems())
	}
}

func TestNoAuthorMeansIncidentOnly(t *testing.T) {
	st := &fakeStore{evs: someEvents()}
	w := New(st, nil, nil, Options{Delay: -1}, nil)
	run(t, w, loopIncident())
	if len(st.incidents) != 1 || w.Postmortems() != 0 || w.Failed() != 0 {
		t.Fatalf("incidents=%d postmortems=%d failed=%d", len(st.incidents), w.Postmortems(), w.Failed())
	}
}

func TestInsertFailureStillPostsPostmortem(t *testing.T) {
	st := &fakeStore{evs: someEvents(), insertErr: errors.New("db down")}
	po := &posted{}
	w := New(st, &fakeAuthor{reply: "written"}, po.post, Options{Delay: -1}, nil)
	run(t, w, loopIncident())

	if len(po.text) != 1 || len(st.postmortem) != 0 {
		t.Fatalf("posted=%d stored=%d (want posted without storing)", len(po.text), len(st.postmortem))
	}
}

func TestNoEventsSkipsTheModel(t *testing.T) {
	st := &fakeStore{}
	au := &fakeAuthor{reply: "x"}
	w := New(st, au, nil, Options{Delay: -1}, nil)
	run(t, w, loopIncident())
	if au.calls != 0 || w.Failed() != 1 {
		t.Fatalf("model calls=%d failed=%d; with nothing recorded the model must not be asked", au.calls, w.Failed())
	}
}

func TestQueryFailureIsCounted(t *testing.T) {
	st := &fakeStore{queryErr: errors.New("db down")}
	au := &fakeAuthor{reply: "x"}
	w := New(st, au, nil, Options{Delay: -1}, nil)
	run(t, w, loopIncident())
	if au.calls != 0 || w.Failed() != 1 {
		t.Fatalf("calls=%d failed=%d", au.calls, w.Failed())
	}
}

func TestWaitsBeforeReadingEvents(t *testing.T) {
	st := &fakeStore{evs: someEvents()}
	w := New(st, &fakeAuthor{reply: "x"}, nil, Options{Delay: 80 * time.Millisecond}, nil)
	start := time.Now()
	w.Start()
	w.Submit(loopIncident())
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		q := st.queriedAt
		st.mu.Unlock()
		if !q.IsZero() {
			if q.Sub(start) < 70*time.Millisecond {
				t.Fatalf("events read after %s, before the %s delay", q.Sub(start), 80*time.Millisecond)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			w.Close(ctx)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("worker never read the events")
}

func TestCloseDoesNotWaitOutTheDelay(t *testing.T) {
	st := &fakeStore{evs: someEvents()}
	w := New(st, &fakeAuthor{reply: "x"}, nil, Options{Delay: time.Hour}, nil)
	w.Start()
	w.Submit(loopIncident())
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.Close(ctx)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Close took %s: shutdown must not wait out the delay", time.Since(start))
	}
	if w.Postmortems() != 1 {
		t.Fatalf("queued incident should still be processed on shutdown, postmortems=%d", w.Postmortems())
	}
}

func TestSubmitNeverBlocksWhenFull(t *testing.T) {
	au := &fakeAuthor{reply: "x", block: make(chan struct{})}
	w := New(&fakeStore{evs: someEvents()}, au, nil, Options{Delay: -1, Buffer: 2}, nil)
	w.Start()

	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			w.Submit(loopIncident())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Submit blocked while the model was slow")
	}
	if w.Dropped() == 0 {
		t.Fatal("overflow must be counted")
	}
	close(au.block)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.Close(ctx)
	if w.Submit(loopIncident()) {
		t.Fatal("Submit after Close must be rejected")
	}
}

type panicStore struct{ fakeStore }

func (p *panicStore) InsertIncident(context.Context, store.Incident) (int64, error) { panic("boom") }

func TestPanicDoesNotKillTheWorker(t *testing.T) {
	w := New(&panicStore{}, nil, nil, Options{Delay: -1}, nil)
	run(t, w, loopIncident(), loopIncident())
	if w.Failed() != 2 {
		t.Fatalf("failed = %d, want 2 (both incidents attempted)", w.Failed())
	}
}
