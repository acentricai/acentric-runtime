package quickjs

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/executors"
)

func TestRunnerDeterministicReplayAndSequencing(t *testing.T) {
	ctx := context.Background()
	runner := New()

	script := `
		const r0 = Math.random();
		const t0 = Date.now();
		const [a, b] = await Promise.all([
			tools.echo({ n: 1 }),
			tools.echo({ n: 2 }),
		]);
		text("done:" + a.v + "," + b.v);
		return { r0, t0, t1: Date.now(), sum: a.v + b.v };
	`

	runOnce := func() executors.CodeEnd {
		var mu sync.Mutex
		var calls []executors.CodeCall
		callCh := make(chan executors.CodeCall, 4)

		run, err := runner.Start(ctx, executors.CodeStart{
			Script:    script,
			StartedAt: 1_700_000_000_000,
			Seed:      42,
			Tools:     []executors.CodeTool{{Name: "echo", JS: "echo", Description: "echo"}},
			Timeout:   5 * time.Second,
		}, func(c executors.CodeCall) {
			mu.Lock()
			calls = append(calls, c)
			mu.Unlock()
			callCh <- c
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		c1 := <-callCh
		c2 := <-callCh

		// Deliver seq=2 BEFORE seq=1 to verify strict seq ordering inside the VM.
		if err := run.Deliver(2, 1_700_000_002_000, c2.ID, executors.CodeOutcome{
			OK:    true,
			Value: json.RawMessage(`{"v":20}`),
		}); err != nil {
			t.Fatalf("Deliver #2: %v", err)
		}
		if err := run.Deliver(1, 1_700_000_001_000, c1.ID, executors.CodeOutcome{
			OK:    true,
			Value: json.RawMessage(`{"v":10}`),
		}); err != nil {
			t.Fatalf("Deliver #1: %v", err)
		}

		<-run.Done()
		return run.End()
	}

	end1 := runOnce()
	end2 := runOnce()

	if !end1.OK || !end2.OK {
		t.Fatalf("expected OK runs, got end1=%+v end2=%+v", end1, end2)
	}
	if string(end1.Value) != string(end2.Value) {
		t.Fatalf("non-deterministic replay: %s != %s", string(end1.Value), string(end2.Value))
	}
	if len(end1.Output) != 1 || end1.Output[0].Text != "done:10,20" {
		t.Fatalf("unexpected output: %+v", end1.Output)
	}
	var res struct {
		T0  int64 `json:"t0"`
		T1  int64 `json:"t1"`
		Sum int   `json:"sum"`
	}
	if err := json.Unmarshal(end1.Value, &res); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if res.T0 != 1_700_000_000_000 || res.T1 != 1_700_000_002_000 || res.Sum != 30 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestRunnerStopAndTimeout(t *testing.T) {
	ctx := context.Background()
	runner := New()

	// Stop() aborts an infinite loop cleanly.
	r1, err := runner.Start(ctx, executors.CodeStart{
		Script:  `while (true) {}`,
		Timeout: 5 * time.Second,
	}, func(executors.CodeCall) {})
	if err != nil {
		t.Fatalf("Start loop: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	r1.Stop()
	<-r1.Done()
	if end := r1.End(); end.OK || end.ErrKind != executors.CodeErrAborted {
		t.Fatalf("Stop end = %+v, want ErrKind=%q", end, executors.CodeErrAborted)
	}

	// Timeout stops a script that exceeds its wall-time budget.
	r2, err := runner.Start(ctx, executors.CodeStart{
		Script:  `while (true) {}`,
		Timeout: 80 * time.Millisecond,
	}, func(executors.CodeCall) {})
	if err != nil {
		t.Fatalf("Start timeout: %v", err)
	}
	<-r2.Done()
	if end := r2.End(); end.OK || end.ErrKind != executors.CodeErrTimeout {
		t.Fatalf("Timeout end = %+v, want ErrKind=%q", end, executors.CodeErrTimeout)
	}

	// Context cancellation aborts an infinite loop promptly (without waiting for Timeout).
	cancelCtx, cancel := context.WithCancel(ctx)
	r3, err := runner.Start(cancelCtx, executors.CodeStart{
		Script:  `while (true) {}`,
		Timeout: 10 * time.Second,
	}, func(executors.CodeCall) {})
	if err != nil {
		t.Fatalf("Start cancel: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-r3.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("ctx cancellation did not interrupt tight JS loop promptly")
	}
	if end := r3.End(); end.OK || end.ErrKind != executors.CodeErrAborted {
		t.Fatalf("Cancel end = %+v, want ErrKind=%q", end, executors.CodeErrAborted)
	}

	// Stalled promise (no pending call) fails immediately as a script error.
	r4, err := runner.Start(ctx, executors.CodeStart{
		Script:  `await new Promise(() => {});`,
		Timeout: 5 * time.Second,
	}, func(executors.CodeCall) {})
	if err != nil {
		t.Fatalf("Start stalled: %v", err)
	}
	<-r4.Done()
	if end := r4.End(); end.OK || end.ErrKind != executors.CodeErrScript {
		t.Fatalf("Stalled end = %+v, want ErrKind=%q", end, executors.CodeErrScript)
	}
}
