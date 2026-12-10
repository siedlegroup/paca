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

	"github.com/tetratelabs/wazero/api"

	plugindom "github.com/Paca-AI/api/internal/domain/plugin"
)

// The traps in this file reproduce the production wedge recorded on PE-534:
//
//	plugin "com.paca.github": write HandleRequest payload: plugin: malloc failed: wasm error: unreachable
//
// after which every GitHub-bound call fails the same way until the pod
// restarts. The plugin's own allocator traps, and the per-call ResetAllocator
// runs inside the same dead module, so nothing can repair it: only replacing
// the instance recovers.
//
// The tests assert on *which module served a call*, not on the error text: a
// replace is only meaningful if a later call lands on a different module.

const trappablePluginName = "test.trappable"

var (
	trapWasmOnce sync.Once
	trapWasmPath string
	trapWasmErr  error
)

// buildTrapFixture compiles testdata/trapplugin into a wasip1 reactor module
// whose paca_malloc traps on demand (SetTrap(1)). Like buildFetchFixture it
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
// limits and a capturable logger. concurrency comes from the manifest, as it
// does in a real install.
func loadTrapPlugin(t *testing.T, limits ResourceLimits, concurrency int) (*Runtime, *bytes.Buffer) {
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
			Backend: &plugindom.BackendManifest{
				EventSubscriptions: []string{"trap.topic"},
				Concurrency:        concurrency,
			},
		},
	}
	if err := rt.Load(context.Background(), p); err != nil {
		t.Fatalf("load trap fixture: %v", err)
	}
	t.Cleanup(func() { rt.Unload(context.Background(), trappablePluginName) })
	return rt, &logBuf
}

func moduleAt(t *testing.T, rt *Runtime, i int) api.Module {
	t.Helper()
	inst := instanceFor(rt, trappablePluginName)
	inst.modsMu.Lock()
	defer inst.modsMu.Unlock()
	if i >= len(inst.mods) {
		t.Fatalf("instance %d of %d", i, len(inst.mods))
	}
	return inst.mods[i]
}

// trapNextCall makes the given slot's next paca_malloc trap.
func trapNextCall(t *testing.T, rt *Runtime) {
	t.Helper()
	inst := instanceFor(rt, trappablePluginName)
	inst.modsMu.Lock()
	m := inst.mods[0]
	inst.modsMu.Unlock()
	fn := m.ExportedFunction("SetTrap")
	if fn == nil {
		t.Fatal("trap fixture does not export SetTrap")
	}
	if _, err := fn.Call(context.Background(), 1); err != nil {
		t.Fatalf("SetTrap: %v", err)
	}
}

// TestCallExport_UnrecoverableCall_IsRecycledForTheNextCaller is the core
// contract of PE-534 item 1: a call that leaves an instance unusable must not
// leave the plugin down. The trapping call still fails (the instance was
// already beyond saving); the *next* caller must be served by a fresh module,
// and the one after that must stay on it — replacing per call would be the bug
// this guards against.
func TestCallExport_UnrecoverableCall_IsRecycledForTheNextCaller(t *testing.T) {
	rt, logBuf := loadTrapPlugin(t, DefaultResourceLimits(), 0)
	ctx := context.Background()

	first := moduleAt(t, rt, 0)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("healthy call failed: %v", err)
	}

	trapNextCall(t, rt)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err == nil {
		t.Fatal("expected the trapping call to fail")
	} else if !strings.Contains(err.Error(), "malloc failed") {
		t.Fatalf("expected a malloc failure, got: %v", err)
	}

	// The swap is paid by the next caller: it is served by a replacement, and
	// the trapping module is retired.
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("call on the replacement failed: %v", err)
	}
	second := moduleAt(t, rt, 0)
	if second == first {
		t.Fatal("next caller was served by the poisoned module -- it was not replaced")
	}
	if !first.IsClosed() {
		t.Fatal("the retired module was left open: its memory leaks until unload")
	}
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("second call on the replacement failed: %v", err)
	}
	if third := moduleAt(t, rt, 0); third != second {
		t.Fatal("module churned on a healthy call -- replacement must not happen per call")
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "plugin: instance replaced") {
		t.Fatalf("expected a replacement to be logged, got: %s", logs)
	}
	if !strings.Contains(logs, "reason=\"unrecoverable call\"") && !strings.Contains(logs, "unrecoverable call") {
		t.Fatalf("expected the log to name the reason, got: %s", logs)
	}
}

// TestCallExport_RecoverableAllocatorFailure_DoesNotRecycle pins the other half
// of the classification: an out-of-bounds write that ResetAllocator repairs
// (the shape of TestHandleRequest_AllocatorFailure_RecoveredByReset) must be
// served by the *same* module afterwards. Replacing here would pay a module
// instantiation — and a fresh Init — for a normal oversized request.
func TestCallExport_RecoverableAllocatorFailure_DoesNotRecycle(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.MaxRequestBodyBytes = 0 // let the write reach wazero's bounds check
	rt, logBuf := loadTrapPlugin(t, limits, 0)
	ctx := context.Background()

	before := moduleAt(t, rt, 0)
	huge := make([]byte, 200*1024*1024)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, huge); err == nil {
		t.Fatal("expected the oversized write to fail")
	}
	if after := moduleAt(t, rt, 0); after != before {
		t.Fatal("a reset-recoverable allocator failure replaced the module")
	}
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("hi")); err != nil {
		t.Fatalf("instance did not recover by reset: %v", err)
	}
	if strings.Contains(logBuf.String(), "plugin: instance replaced") {
		t.Fatalf("a recoverable failure was logged as a replacement: %s", logBuf.String())
	}
}

// TestCallExport_PayloadTooLarge_DoesNotRecycle pins the pre-check: rejecting
// an oversized payload never touches the module, so it must not retire it.
func TestCallExport_PayloadTooLarge_DoesNotRecycle(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.MaxRequestBodyBytes = 1024
	rt, _ := loadTrapPlugin(t, limits, 0)
	ctx := context.Background()

	before := moduleAt(t, rt, 0)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, make([]byte, 2048)); err == nil {
		t.Fatal("expected the oversized request to be rejected")
	}
	if after := moduleAt(t, rt, 0); after != before {
		t.Fatal("rejecting an oversized payload replaced the module")
	}
}

// TestCallExport_CallCap_RecyclesOnceAtTheCap pins the slow-leak half: an
// instance that only degrades with use must not live until the next restart.
// The replacement happens on the call *after* the cap, and exactly once.
func TestCallExport_CallCap_RecyclesOnceAtTheCap(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.RecycleAfterCalls = 3
	rt, logBuf := loadTrapPlugin(t, limits, 0)
	ctx := context.Background()

	first := moduleAt(t, rt, 0)
	for i := 0; i < 3; i++ {
		if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
	}
	if after := moduleAt(t, rt, 0); after != first {
		t.Fatal("module was replaced before the cap was reached")
	}

	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("call at the cap failed: %v", err)
	}
	second := moduleAt(t, rt, 0)
	if second == first {
		t.Fatal("module was not replaced at the call cap")
	}
	// The counter belongs to the instance, so the replacement starts at zero.
	inst := instanceFor(rt, trappablePluginName)
	inst.stateMu.Lock()
	served := inst.calls[second]
	inst.stateMu.Unlock()
	if served != 1 {
		t.Fatalf("replacement served %d calls, want 1", served)
	}
	for i := 0; i < 2; i++ {
		if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
			t.Fatalf("call %d on replacement failed: %v", i, err)
		}
		if third := moduleAt(t, rt, 0); third != second {
			t.Fatalf("module churned after %d calls on the replacement -- the counter must restart on it", i+1)
		}
	}
	if n := strings.Count(logBuf.String(), "plugin: instance replaced"); n != 1 {
		t.Fatalf("expected exactly one replacement, got %d: %s", n, logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "call cap reached") {
		t.Fatalf("expected the cap reason in the log, got: %s", logBuf.String())
	}
}

// TestCallCap_Disabled_KeepsTheModuleForever pins that 0 (and "off") means
// "never replace on a cap", so an operator can turn the knob off.
func TestCallCap_Disabled_KeepsTheModuleForever(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.RecycleAfterCalls = 0
	rt, logBuf := loadTrapPlugin(t, limits, 0)
	ctx := context.Background()

	before := moduleAt(t, rt, 0)
	for i := 0; i < 20; i++ {
		if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
	}
	if after := moduleAt(t, rt, 0); after != before {
		t.Fatal("module was replaced with the cap disabled")
	}
	if strings.Contains(logBuf.String(), "plugin: instance replaced") {
		t.Fatalf("unexpected replacement: %s", logBuf.String())
	}
}

// TestCallCap_Concurrent_RecyclesOncePerCap pins that the cap is counted per
// module, not per call in flight: racing callers must not replace a module
// more often than its cap allows.
func TestCallCap_Concurrent_RecyclesOncePerCap(t *testing.T) {
	limits := DefaultResourceLimits()
	limits.RecycleAfterCalls = 5
	rt, logBuf := loadTrapPlugin(t, limits, 0)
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
	// One instance, cap 5, 20 calls: at least 4 replacements (one per 5 calls)
	// and at most 20 (a replacement per call), so bound the over-counting.
	if n := strings.Count(logBuf.String(), "plugin: instance replaced"); n > 8 {
		t.Fatalf("20 concurrent calls at a cap of 5 caused %d replacements -- the cap is over-counting: %s", n, logBuf.String())
	}
}

// TestDispatchEvent_UnrecoverableCall_RetiresTheModule pins the event path:
// it has no next caller of its own, but the module it wrote into must never
// serve another call.
func TestDispatchEvent_UnrecoverableCall_RetiresTheModule(t *testing.T) {
	rt, _ := loadTrapPlugin(t, DefaultResourceLimits(), 0)
	ctx := context.Background()

	first := moduleAt(t, rt, 0)
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("healthy call failed: %v", err)
	}

	trapNextCall(t, rt)
	inst := instanceFor(rt, trappablePluginName)
	if _, err := rt.dispatchEvent(ctx, inst, "trap.topic", []byte("{}")); err == nil {
		t.Fatal("expected the trapping event dispatch to report an error")
	}
	if _, err := rt.HandleRequest(ctx, trappablePluginName, []byte("{}")); err != nil {
		t.Fatalf("call after the trapping event failed: %v", err)
	}
	if after := moduleAt(t, rt, 0); after == first {
		t.Fatal("the module a trapping event wrote into is still serving calls")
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
