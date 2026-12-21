package ptymgr

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkflowScopedPTYReplayAttachDetachResizeAndExit(t *testing.T) {
	mgr := NewManager(64 * 1024)
	defer mgr.CloseAll()

	// Unknown kind must be rejected.
	if _, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    Kind("arbitrary_shell"),
		Command: []string{"sh"},
	}); err == nil {
		t.Fatal("expected unknown PTY kind to be rejected")
	}

	sessID, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    KindPausedNodeShell,
		Command: []string{"sh", "-c", "printf 'hello-pty\\n'; read line; printf 'got:%s\\n' \"$line\""},
		Dir:     t.TempDir(),
		Rows:    24,
		Cols:    80,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// Give the shell a moment to emit initial greeting into the ring-buffer BEFORE attaching.
	time.Sleep(100 * time.Millisecond)

	replay1, live1, detach1, err := mgr.Attach(sessID)
	if err != nil {
		t.Fatalf("Attach 1: %v", err)
	}
	if !strings.Contains(string(replay1), "hello-pty") {
		select {
		case chunk := <-live1:
			if !strings.Contains(string(replay1)+string(chunk), "hello-pty") {
				t.Fatalf("expected hello-pty in replay or live, got replay=%q live=%q", string(replay1), string(chunk))
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for hello-pty, replay=%q", string(replay1))
		}
	}
	// Detach client 1; session must survive detach!
	detach1()

	// Re-attach client 2: must see hello-pty from replay ring-buffer!
	replay2, live2, detach2, err := mgr.Attach(sessID)
	if err != nil {
		t.Fatalf("Attach 2: %v", err)
	}
	defer detach2()
	if !strings.Contains(string(replay2), "hello-pty") {
		t.Fatalf("expected re-attach replay buffer to contain hello-pty, got %q", string(replay2))
	}

	if err := mgr.Resize(sessID, 40, 120); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if err := mgr.WriteInput(sessID, []byte("ping42\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}

	var got strings.Builder
	deadline := time.After(3 * time.Second)
	for !strings.Contains(got.String(), "got:ping42") {
		select {
		case b, ok := <-live2:
			if !ok {
				goto doneRead
			}
			got.Write(b)
		case <-deadline:
			t.Fatalf("timed out waiting for got:ping42, got %q", got.String())
		}
	}
doneRead:
	code, err := mgr.Wait(sessID)
	if err != nil || code != 0 {
		t.Fatalf("expected clean exit 0, got code=%d err=%v", code, err)
	}
}

func TestPTYAttachConcurrentWithExitNoDeadlock(t *testing.T) {
	mgr := NewManager(16 * 1024)
	defer mgr.CloseAll()

	for i := 0; i < 15; i++ {
		sessID, err := mgr.StartSession(context.Background(), StartPTYRequest{
			Kind:    KindVendorLogin,
			Command: []string{"sh", "-c", "printf 'quick-exit\\n'"},
			Dir:     t.TempDir(),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, live, detach, err := mgr.Attach(sessID)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			for range live {
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("iteration %d: Attach live channel deadlocked on rapid exit", i)
		}
		detach()
		_, _ = mgr.Wait(sessID)
	}
}

func TestPTYKindAnalysisAllowed(t *testing.T) {
	mgr := NewManager(16 * 1024)
	defer mgr.CloseAll()

	sessID, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    KindAnalysis,
		Command: []string{"sh", "-c", "printf 'analysis-ready\\n'"},
		Dir:     t.TempDir(),
		Harness: "mock",
	})
	if err != nil {
		t.Fatalf("StartSession(KindAnalysis): %v", err)
	}

	info, err := mgr.GetInfo(sessID)
	if err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	if info.Kind != KindAnalysis {
		t.Fatalf("expected session kind %q, got %q", KindAnalysis, info.Kind)
	}
	if info.Harness != "mock" {
		t.Fatalf("expected harness %q, got %q", "mock", info.Harness)
	}

	replay, live, detach, err := mgr.Attach(sessID)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer detach()

	var out strings.Builder
	out.Write(replay)
	deadline := time.After(3 * time.Second)
	for !strings.Contains(out.String(), "analysis-ready") {
		select {
		case chunk, ok := <-live:
			if !ok {
				goto done
			}
			out.Write(chunk)
		case <-deadline:
			t.Fatalf("timed out waiting for analysis-ready, got %q", out.String())
		}
	}
done:
	if !strings.Contains(out.String(), "analysis-ready") {
		t.Fatalf("expected analysis-ready output, got %q", out.String())
	}
	code, err := mgr.Wait(sessID)
	if err != nil || code != 0 {
		t.Fatalf("expected clean exit 0, got code=%d err=%v", code, err)
	}
}

func TestPTYExplicitEnvReplacesHostEnvironment(t *testing.T) {
	t.Setenv("CART_SECRET_SHOULD_NOT_LEAK", "super-secret-value")
	mgr := NewManager(16 * 1024)
	defer mgr.CloseAll()

	sessID, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    KindAnalysis,
		Command: []string{"/bin/sh", "-c", "printf 'ALLOWED=%s SECRET=%s TERM=%s\\n' \"$CART_ALLOWED_VAR\" \"$CART_SECRET_SHOULD_NOT_LEAK\" \"$TERM\""},
		Dir:     t.TempDir(),
		Env:     []string{"PATH=/usr/bin:/bin", "CART_ALLOWED_VAR=visible-ok", "TERM=xterm-256color"},
	})
	if err != nil {
		t.Fatalf("StartSession(explicit env): %v", err)
	}

	replay, live, detach, err := mgr.Attach(sessID)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer detach()

	var out strings.Builder
	out.Write(replay)
	deadline := time.After(3 * time.Second)
	for {
		select {
		case chunk, ok := <-live:
			if !ok {
				goto done
			}
			out.Write(chunk)
		case <-deadline:
			t.Fatalf("timed out waiting for PTY exit, got %q", out.String())
		}
	}
done:
	got := out.String()
	if !strings.Contains(got, "ALLOWED=visible-ok") || !strings.Contains(got, "TERM=xterm-256color") {
		t.Fatalf("expected explicit env vars in PTY output, got %q", got)
	}
	if strings.Contains(got, "super-secret-value") {
		t.Fatalf("host secret env var leaked into PTY despite explicit req.Env: %q", got)
	}
	code, err := mgr.Wait(sessID)
	if err != nil || code != 0 {
		t.Fatalf("expected clean exit 0, got code=%d err=%v", code, err)
	}
}

func TestPTYKindADRProposeAllowed(t *testing.T) {
	mgr := NewManager(16 * 1024)
	defer mgr.CloseAll()

	// Unknown kind must remain rejected and list adr_propose as an allowed kind.
	_, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    Kind("unknown_adr_kind"),
		Command: []string{"sh"},
	})
	if err == nil {
		t.Fatal("expected unknown PTY kind to be rejected")
	}
	if !strings.Contains(err.Error(), string(KindADRPropose)) {
		t.Fatalf("expected unsupported-kind error to mention %q, got %v", KindADRPropose, err)
	}

	dir := t.TempDir()
	sessID, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    KindADRPropose,
		Command: []string{"sh", "-c", "printf 'adr-propose-ready\\n'"},
		Dir:     dir,
		Harness: "mock",
	})
	if err != nil {
		t.Fatalf("StartSession(KindADRPropose): %v", err)
	}

	info, err := mgr.GetInfo(sessID)
	if err != nil {
		t.Fatalf("GetInfo: %v", err)
	}
	if info.Kind != KindADRPropose {
		t.Fatalf("expected session kind %q, got %q", KindADRPropose, info.Kind)
	}
	if info.Dir != dir {
		t.Fatalf("expected dir %q, got %q", dir, info.Dir)
	}
	if info.Harness != "mock" {
		t.Fatalf("expected harness %q, got %q", "mock", info.Harness)
	}

	replay, live, detach, err := mgr.Attach(sessID)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer detach()

	var out strings.Builder
	out.Write(replay)
	deadline := time.After(3 * time.Second)
	for !strings.Contains(out.String(), "adr-propose-ready") {
		select {
		case chunk, ok := <-live:
			if !ok {
				goto done
			}
			out.Write(chunk)
		case <-deadline:
			t.Fatalf("timed out waiting for adr-propose-ready, got %q", out.String())
		}
	}
done:
	if !strings.Contains(out.String(), "adr-propose-ready") {
		t.Fatalf("expected adr-propose-ready output, got %q", out.String())
	}
	code, err := mgr.Wait(sessID)
	if err != nil || code != 0 {
		t.Fatalf("expected clean exit 0, got code=%d err=%v", code, err)
	}
	if err := mgr.WriteInput(sessID, []byte("after-exit\n")); err == nil {
		t.Fatal("expected WriteInput after exit to fail on closed session")
	}

	// Verify active KindADRPropose sessions clean up properly on CloseAll.
	longID, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    KindADRPropose,
		Command: []string{"sh", "-c", "sleep 30"},
		Dir:     dir,
	})
	if err != nil {
		t.Fatalf("StartSession(KindADRPropose long-lived): %v", err)
	}
	longInfo, err := mgr.GetInfo(longID)
	if err != nil {
		t.Fatalf("GetInfo(long): %v", err)
	}
	if longInfo.Kind != KindADRPropose {
		t.Fatalf("expected long session kind %q, got %q", KindADRPropose, longInfo.Kind)
	}
	doneCh, err := mgr.Done(longID)
	if err != nil {
		t.Fatalf("Done(long): %v", err)
	}

	mgr.CloseAll()

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for KindADRPropose session cleanup after CloseAll")
	}
	if err := mgr.WriteInput(longID, []byte("after-close\n")); err == nil {
		t.Fatal("expected WriteInput after CloseAll to fail on closed session")
	}
}

func TestPTYOnExitFiresOnceOnNaturalExit(t *testing.T) {
	mgr := NewManager(16 * 1024)
	defer mgr.CloseAll()

	var calls atomic.Int32
	sessID, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    KindVendorLogin,
		Command: []string{"sh", "-c", "printf 'done\\n'"},
		Dir:     t.TempDir(),
		OnExit: func() {
			calls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	code, err := mgr.Wait(sessID)
	if err != nil || code != 0 {
		t.Fatalf("expected clean exit 0, got code=%d err=%v", code, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected OnExit to fire exactly once after natural exit, got %d", got)
	}

	// Subsequent CloseAll calls must not fire OnExit again.
	mgr.CloseAll()
	mgr.CloseAll()
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected OnExit count to remain 1 after CloseAll, got %d", got)
	}
}

func TestPTYOnExitFiresOnceOnCloseAll(t *testing.T) {
	mgr := NewManager(16 * 1024)

	var calls atomic.Int32
	sessID, err := mgr.StartSession(context.Background(), StartPTYRequest{
		Kind:    KindVendorLogin,
		Command: []string{"sh", "-c", "sleep 30"},
		Dir:     t.TempDir(),
		OnExit: func() {
			calls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	doneCh, err := mgr.Done(sessID)
	if err != nil {
		t.Fatalf("Done: %v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("expected OnExit not to fire while session is running, got %d", got)
	}

	mgr.CloseAll()
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected OnExit to fire exactly once on CloseAll, got %d", got)
	}

	// Wait for session.pump() to observe process exit and finish; OnExit must still have fired only once.
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session done channel after CloseAll")
	}

	mgr.CloseAll()
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected OnExit count to remain 1 after pump completion and repeated CloseAll, got %d", got)
	}
}

func TestPTYOnExitFiresOnceUnderConcurrentExitAndCloseAll(t *testing.T) {
	for i := 0; i < 15; i++ {
		mgr := NewManager(16 * 1024)
		var calls atomic.Int32
		sessID, err := mgr.StartSession(context.Background(), StartPTYRequest{
			Kind:    KindVendorLogin,
			Command: []string{"sh", "-c", "printf 'race\\n'"},
			Dir:     t.TempDir(),
			OnExit: func() {
				calls.Add(1)
			},
		})
		if err != nil {
			t.Fatalf("iteration %d: StartSession: %v", i, err)
		}
		doneCh, err := mgr.Done(sessID)
		if err != nil {
			t.Fatalf("iteration %d: Done: %v", i, err)
		}

		mgr.CloseAll()
		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("iteration %d: timed out waiting for session exit", i)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("iteration %d: expected OnExit count 1, got %d", i, got)
		}
	}
}
