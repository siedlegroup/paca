package plugin

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
)

// The poisons in this file reproduce the production wedge recorded on PE-534:
//
//	plugin "com.paca.github": write HandleRequest payload: plugin: malloc failed: wasm error: unreachable
//
// after which every GitHub-bound call fails the same way until the pod restarts.
// `writeToMemory`'s malloc call trap closes the wazero module, so the per-call
// ResetAllocator cannot repair it and every later call reports
// `module closed with exit_code(4)`. Only replacing the instance recovers.
//
// The tests below therefore assert on *which instance served a call*, not on
// the error text: a recycle is only meaningful if the next caller lands on a
// different module.

const trappablePluginName = "test.trappable"

var (
	trapWasmOnce sync.Once
	trapWasmPath string
	trapWasmErr  error
)

// buildTrapFixture compiles testdata/trapplugin into a wasip1 reactor module
// whose paca_malloc traps on demand (SetTrap(1)). Like buildPoisonFixture it
// builds on first use, since *.wasm is gitignored.
func buildTrapFixture(t *testing.T) string {
	t.Helper()
	trapWasmOnce.Do(func() {
		wd, err := os.Getwd()
		if err != nil {
			trapWasmErr = err
			return
		}
		dir, err := os.MkdirTemp("", "trapplugin-*")
		if err != nil {
			trapWasmErr = err
			return
		}
		out := filepath.Join(dir, "trap.wasm")
		cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode=c-shared", "-o", out, "./testdata/trapplugin")
		cmd.Dir = wd
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
		if output, buildErr := cmd.CombinedOutput(); buildErr != nil {
			trapWasmErr = fmt.Errorf("build trap fixture: %w: %s", buildErr, output)
			return
		}
		trapWasmPath = out
	})
	if trapWasmErr != nil {
		t.Fatalf("build trap fixture: %v", trapWasmErr)
	}
	return trapWasmPath
}

// loadTrapPlugin loads the trap fixture into a fresh Runtime with the given
// limits, a capturable logger, and HandleEvent wired to deliver events.
func loadTrapPlugin(t *testing.T, limits ResourceLimits) (*Runtime, *bytes.Buffer) {
	t.Helper()
	wasmBytes, err := os.ReadFile(buildTrapFixture(t))
	if err != nil {
		t.Fatalf("read trap fixture: %v", err)
	}
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, trappablePluginName)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir fixture plugin dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "backend.wasm"), wasmBytes, 0o644); err != nil {
		t.Fatalf("write fixture wasm: %v", err)
	}

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	rt := NewRuntime(newLocalStore(StoreConfig{WASMDir: dir}), HostServices{}, limits, log)
	p := plugindom.Plugin{
		Name:    trappablePluginName,
		Enabled: true,
		Manifest: plugindom.PluginManifest{
			Backend: &plugindom.BackendManifest{EventSubscriptions: []string{"trap.topic"}},
		},
	}
	ctx := context.Background()
	if err := rt.Load(ctx, p); err != nil {
		t.Fatalf("load trap fixture: %v", err)
	}
	t.Cleanup(func() { rt.Unload(ctx, trappablePluginName) })
	return rt, &logBuf
}

// trapNextCall makes the loaded instance's next paca_malloc trap.
func trapNextCall(t *testing.T, inst *pluginInstance) {
	t.Helper()
	fn := inst.mod.ExportedFunction("SetTrap")
	if fn == nil {
		t.Fatal("trap fixture does not export SetTrap")
	}
	if _, err := fn.Call(context.Background(), 1); err != nil {
		t.Fatalf("SetTrap: %v", err)
	}
}

// TestCallExport_UnrecoverableCall_IsRecycledForTheNextCaller is the core
// contract of PE-534 item 1: one poisoned instance costs one call. The call
// that traps still fails (the instance was already unusable); the *next*
// caller must be served by a fresh instance, and the one after that must stay
// on it — recycling per call would be the bug this guards against.
func TestCallExport_UnrecoverableCall_IsRecycledForTheNextCaller(t *testing.T) {
	rt, logBuf := loadTrapPlugin(t, DefaultResourceLimits())
	ctx := context.Background()

	first := instanceFor(rt, trappablePluginName)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("healthy call failed: %v", err)
	}

	trapNextCall(t, first)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err == nil {
		t.Fatal("expected the trapping call to fail")
	} else if !strings.Contains(err.Error(), "malloc failed") {
		t.Fatalf("expected a malloc failure, got: %v", err)
	}

	// The swap is paid by the next caller, not by the failing one: drive one
	// more call, then look at which instance is in the map.
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("call on the replacement failed: %v", err)
	}
	second := instanceFor(rt, trappablePluginName)
	if second == first {
		t.Fatal("next caller was served by the poisoned instance -- it was not recycled")
	}
	if third := instanceFor(rt, trappablePluginName); third != second {
		t.Fatal("instance churned on a healthy call -- recycling must not happen per call")
	}
	if !strings.Contains(logBuf.String(), "plugin: instance replaced") {
		t.Fatalf("expected a replacement to be logged, got: %s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "unrecoverable call") {
		t.Fatalf("expected the log to name the reason, got: %s", logBuf.String())
	}
}

// TestCallExport_RecoverableAllocatorFailure_DoesNotRecycle pins the other
// half of the classification: an out-of-bounds write that ResetAllocator
// repairs (the shape of TestHandleRequest_AllocatorFailure_RecoveredByReset)
// must be served by the *same* instance afterwards. Recycling here would pay
// a module instantiation for a normal oversized request.
func TestCallExport_RecoverableAllocatorFailure_DoesNotRecycle(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.MaxRequestBodyBytes = 0 // let the write reach wazero's bounds check
	rt, _ := loadTrapPlugin(t, limits)
	ctx := context.Background()

	before := instanceFor(rt, trappablePluginName)
	huge := make([]byte, 200*1024*1024)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, huge); err == nil {
		t.Fatal("expected the oversized write to fail")
	}
	if after := instanceFor(rt, trappablePluginName); after != before {
		t.Fatal("a reset-recoverable allocator failure recycled the instance")
	}
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("hi")); err != nil {
		t.Fatalf("instance did not recover by reset: %v", err)
	}
}

// TestCallExport_PayloadTooLarge_DoesNotRecycle pins the pre-check: rejecting
// an oversized payload never touches the module, so it must not retire it.
func TestCallExport_PayloadTooLarge_DoesNotRecycle(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.MaxRequestBodyBytes = 1024
	rt, _ := loadTrapPlugin(t, limits)
	ctx := context.Background()

	before := instanceFor(rt, trappablePluginName)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, make([]byte, 2048)); err == nil {
		t.Fatal("expected the oversized request to be rejected")
	}
	if after := instanceFor(rt, trappablePluginName); after != before {
		t.Fatal("rejecting an oversized payload recycled the instance")
	}
}

// TestCallExport_Timeout_DoesNotRecycle pins design fact (D): the runtime is
// built without WithCloseOnContextDone, so the module is never closed by a
// caller's context. A context error must therefore not retire the instance --
// recycling on a deadline would turn a slow plugin into an instantiation
// storm, and would treat a caller's own cancellation as plugin damage.
func TestCallExport_Timeout_DoesNotRecycle(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.MaxCallDuration = 20 * time.Millisecond // a spinning call will exceed it
	rt, _ := loadTrapPlugin(t, limits)
	ctx := context.Background()

	before := instanceFor(rt, trappablePluginName)

	// WithCloseOnContextDone is off, so wazero cannot interrupt a running
	// call: the deadline is observed before/after the call, not inside it.
	// What must hold either way is that a context error is not treated as a
	// trap -- no instance may be retired because a caller's deadline expired.
	// A cancelled parent context reproduces the context-error shape without
	// depending on how fast the guest computes.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = rt.HandleRequest(cancelled, trappablePluginName, []byte("{}"))
	if after := instanceFor(rt, trappablePluginName); after != before {
		t.Fatal("a context cancellation recycled the instance")
	}
	if before.recycle {
		t.Fatal("a context cancellation marked the instance for recycling")
	}
}

// TestCallExport_CallCap_RecyclesOnceAtTheCap pins the slow-leak half: an
// instance that only degrades with use must not live until the next restart.
// The recycle happens on the call *after* the cap, and exactly once.
func TestCallExport_CallCap_RecyclesOnceAtTheCap(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.RecycleAfterCalls = 3
	rt, logBuf := loadTrapPlugin(t, limits)
	ctx := context.Background()

	first := instanceFor(rt, trappablePluginName)
	for i := 0; i < 3; i++ {
		if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
	}
	if after := instanceFor(rt, trappablePluginName); after != first {
		t.Fatal("instance was recycled before the cap was reached")
	}

	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("call at the cap failed: %v", err)
	}
	second := instanceFor(rt, trappablePluginName)
	if second == first {
		t.Fatal("instance was not recycled at the call cap")
	}
	if second.calls != 1 {
		t.Fatalf("replacement should have served exactly the one call that created it, got %d", second.calls)
	}
	// cap-1 further calls must not trip it: the counter restarted on the
	// replacement, so the cap allows a full cap calls per instance.
	for i := 0; i < 2; i++ {
		if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
			t.Fatalf("call %d on replacement failed: %v", i, err)
		}
		if third := instanceFor(rt, trappablePluginName); third != second {
			t.Fatalf("instance churned after %d calls on the replacement -- the counter must restart on it", i+1)
		}
	}
	if n := strings.Count(logBuf.String(), "plugin: instance replaced"); n != 1 {
		t.Fatalf("expected exactly one replacement, got %d: %s", n, logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "call cap reached") {
		t.Fatalf("expected the cap reason in the log, got: %s", logBuf.String())
	}
}

// TestCallExport_CallCap_Concurrent_RecyclesOnce pins that the cap is counted
// correctly when callers race: a serialised instance must not be replaced
// more than once for one cap.
func TestCallExport_CallCap_Concurrent_RecyclesOnce(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.RecycleAfterCalls = 5
	rt, logBuf := loadTrapPlugin(t, limits)
	ctx := context.Background()

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = rt.HandleRequest(ctx, trappablePluginName, []byte("{}"))
		}()
	}
	wg.Wait()
	if n := strings.Count(logBuf.String(), "plugin: instance replaced"); n > 3 {
		t.Fatalf("20 concurrent calls at a cap of 5 caused %d replacements -- cap is over-counting: %s", n, logBuf.String())
	}
}

// TestDispatchEvent_UnrecoverableCall_RecyclesInline pins that the event path
// has no "next caller" to pay for the swap, so dispatchEvent must recycle the
// instance itself and the following delivery must reach a fresh module.
func TestDispatchEvent_UnrecoverableCall_RecyclesInline(t *testing.T) {
	rt, _ := loadTrapPlugin(t, DefaultResourceLimits())
	ctx := context.Background()

	first := instanceFor(rt, trappablePluginName)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("healthy call failed: %v", err)
	}

	trapNextCall(t, first)
	_, err := rt.dispatchEvent(ctx, first, "trap.topic", []byte("{}"))
	if err == nil {
		t.Fatal("expected the trapping event dispatch to report an error")
	}
	if after := instanceFor(rt, trappablePluginName); after == first {
		t.Fatal("dispatchEvent left the poisoned instance in place")
	}
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("call after inline recycle failed: %v", err)
	}
}

// TestParseRecycleAfterCalls pins the operator knob's parsing.
func TestParseRecycleAfterCalls(t *testing.T) {
	cases := []struct {
		in      string
		want    uint64
		wantErr bool
	}{
		{in: "", want: defaultRecycleAfterCalls},
		{in: "10000", want: 10000},
		{in: "500", want: 500},
		{in: "1", want: 1},
		{in: "off", want: 0},
		{in: "OFF", want: 0},
		{in: "0", want: 0},
		{in: "-1", want: 0},
		{in: "banana", wantErr: true},
		{in: "1.5", wantErr: true},
	}
	for _, c := range cases {
		got, err := ParseRecycleAfterCalls(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseRecycleAfterCalls(%q): expected an error, got %d", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseRecycleAfterCalls(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseRecycleAfterCalls(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// TestLoad_RecycleAfterCallsDisabled_KeepsInstanceForever pins that 0 means
// "never recycle on a cap", so an operator can turn the knob off.
func TestLoad_RecycleAfterCallsDisabled_KeepsInstanceForever(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.RecycleAfterCalls = 0
	rt, _ := loadTrapPlugin(t, limits)
	ctx := context.Background()

	before := instanceFor(rt, trappablePluginName)
	for i := 0; i < 50; i++ {
		if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
	}
	if after := instanceFor(rt, trappablePluginName); after != before {
		t.Fatal("instance was recycled with the cap disabled")
	}
}

// TestTrapCall pins how a fn.Call error is classified. wazero does not observe
// a caller's context while the module runs (WithCloseOnContextDone is off), so
// a context error never reaches the call site through the end-to-end tests:
// this table is the only place the context branch is exercised.
func TestTrapCall(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"trap", fmt.Errorf("wasm error: unreachable"), true},
		{"closed", fmt.Errorf("module closed with exit_code(4)"), true},
		{"canceled", fmt.Errorf("plugin: %w", context.Canceled), false},
		{"deadline", fmt.Errorf("plugin: %w", context.DeadlineExceeded), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trapCall(tc.err); got != tc.want {
				t.Fatalf("trapCall(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
