package ptymgr

import (
	"context"
	"strings"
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
