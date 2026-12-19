package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEmbeddedNATSPersistenceDedupAndReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Duplicate msgID must deduplicate (Review Focus #4).
	seq1, dup1, err := s.AppendEvent(ctx, "run-1", "run-1:n1:1:started", []byte(`{"type":"AttemptStarted"}`))
	if err != nil || dup1 {
		t.Fatalf("AppendEvent 1: dup=%v err=%v", dup1, err)
	}
	seq2, dup2, err := s.AppendEvent(ctx, "run-1", "run-1:n1:1:started", []byte(`{"type":"AttemptStarted"}`))
	if err != nil || !dup2 {
		t.Fatalf("AppendEvent 2 expected duplicate=true, got dup=%v err=%v", dup2, err)
	}
	if seq1 != seq2 {
		t.Fatalf("expected deduplicated seq, got %d vs %d", seq1, seq2)
	}

	if err := s.PutEffectCache(ctx, "eff-1", []byte(`{"passed":true}`)); err != nil {
		t.Fatalf("PutEffectCache: %v", err)
	}
	if err := s.PutReplayIndex(ctx, "rep-1", []byte(`{"snapshot":"abc"}`)); err != nil {
		t.Fatalf("PutReplayIndex: %v", err)
	}
	if err := s.PutRunMeta(ctx, "run-1", []byte(`{"run_id":"run-1"}`)); err != nil {
		t.Fatalf("PutRunMeta: %v", err)
	}
	sha, err := s.Blobs().Put([]byte("hello blob payload"))
	if err != nil {
		t.Fatalf("Blobs.Put: %v", err)
	}
	s.Close()

	// Reopen from same directory: verify full durability.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()

	evs, err := s2.ReadEvents(ctx, "run-1", 1)
	if err != nil || len(evs) != 1 {
		t.Fatalf("expected 1 persisted event after restart, got %d (err=%v)", len(evs), err)
	}
	if val, ok, err := s2.GetEffectCache(ctx, "eff-1"); err != nil || !ok || string(val) != `{"passed":true}` {
		t.Fatalf("effect cache mismatch: ok=%v val=%q err=%v", ok, string(val), err)
	}
	if val, ok, err := s2.GetReplayIndex(ctx, "rep-1"); err != nil || !ok || string(val) != `{"snapshot":"abc"}` {
		t.Fatalf("replay index mismatch: ok=%v val=%q err=%v", ok, string(val), err)
	}
	runs, err := s2.ListRunMeta(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected 1 persisted run meta, got %d (err=%v)", len(runs), err)
	}
	blobData, err := s2.Blobs().Get(sha)
	if err != nil || string(blobData) != "hello blob payload" {
		t.Fatalf("blob mismatch: %q err=%v", string(blobData), err)
	}
}

func TestSubscribeEventsCatchUpAndLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if _, _, err := s.AppendEvent(ctx, "run-sub", "m1", []byte(`{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	ch, unsub, err := s.SubscribeEvents(ctx, "run-sub", 1)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}
	defer unsub()

	ev1 := <-ch
	if string(ev1.Payload) != `{"n":1}` {
		t.Fatalf("unexpected historical event: %q", string(ev1.Payload))
	}
	if _, _, err := s.AppendEvent(ctx, "run-sub", "m2", []byte(`{"n":2}`)); err != nil {
		t.Fatal(err)
	}
	ev2 := <-ch
	if string(ev2.Payload) != `{"n":2}` {
		t.Fatalf("unexpected live event: %q", string(ev2.Payload))
	}
}

func TestSubscribeAndConsumeShutdownNoPanicUnderConcurrency(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	pubCtx, pubCancel := context.WithCancel(context.Background())
	go func() {
		for i := 0; i < 100 && pubCtx.Err() == nil; i++ {
			_, _, _ = s.AppendEvent(pubCtx, "run-stress", "", []byte(`{"tick":true}`))
			_ = s.EnqueueWork(pubCtx, "work.executor.stress", "", []byte(`{"tick":true}`))
		}
	}()

	for i := 0; i < 15; i++ {
		cctx, ccancel := context.WithCancel(context.Background())
		ch, unsub, err := s.SubscribeEvents(cctx, "run-stress", 1)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ch:
		case <-time.After(10 * time.Millisecond):
		}
		ccancel()
		unsub()
	}

	wctx, wcancel := context.WithCancel(context.Background())
	stop, err := s.ConsumeWork(wctx, "stress-worker", "work.executor.stress", 4, func(ctx context.Context, msg WorkMsg) error {
		time.Sleep(5 * time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	wcancel()
	stop()
	pubCancel()
}

func TestWorkQueueConcurrencyAndAck(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	var processed atomic.Int32
	done := make(chan struct{})
	stop, err := s.ConsumeWork(ctx, "exec-mock", "work.executor.mock", 1, func(ctx context.Context, msg WorkMsg) error {
		if processed.Add(1) == 2 {
			close(done)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ConsumeWork: %v", err)
	}
	defer stop()

	if err := s.EnqueueWork(ctx, "work.executor.mock", "job-1", []byte(`{"id":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueWork(ctx, "work.executor.mock", "job-2", []byte(`{"id":2}`)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for work queue jobs, processed=%d", processed.Load())
	}
}

func TestWorkQueueNakBackoffPreventsTightSpin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	var mu sync.Mutex
	var times []time.Time
	done := make(chan struct{})

	stop, err := s.ConsumeWork(ctx, "backoff-worker", "work.backoff.test", 1, func(ctx context.Context, msg WorkMsg) error {
		mu.Lock()
		times = append(times, time.Now())
		n := len(times)
		mu.Unlock()
		if n < 3 {
			return errors.New("transient failure")
		}
		close(done)
		return nil
	})
	if err != nil {
		t.Fatalf("ConsumeWork: %v", err)
	}
	defer stop()

	if err := s.EnqueueWork(ctx, "work.backoff.test", "backoff-1", []byte(`{"id":1}`)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for retried work job")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(times) != 3 {
		t.Fatalf("expected 3 deliveries, got %d", len(times))
	}
	d1 := times[1].Sub(times[0])
	d2 := times[2].Sub(times[1])
	if d1 < 150*time.Millisecond {
		t.Fatalf("expected backoff before 2nd delivery (>=150ms), got %s (tight Nak spin)", d1)
	}
	if d2 < 300*time.Millisecond {
		t.Fatalf("expected increasing backoff before 3rd delivery (>=300ms), got %s", d2)
	}
}
