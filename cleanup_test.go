package v8go_test

import (
	"runtime"
	"testing"
	"time"

	v8 "github.com/botify-labs/v8go"
)

func TestContextCleanupReleasesValues(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	for i := 0; i < 100; i++ {
		if _, err := ctx.RunScript("({a: 1})", "cleanup.js"); err != nil {
			t.Fatal(err)
		}
	}
	if n := ctx.RetainedValueCount(); n < 100 {
		t.Fatalf("expected at least 100 retained values, got %d", n)
	}

	ctx.Cleanup()
	if n := ctx.RetainedValueCount(); n != 0 {
		t.Fatalf("expected 0 retained values after Cleanup, got %d", n)
	}

	v, err := ctx.RunScript("1 + 1", "after.js")
	if err != nil {
		t.Fatal(err)
	}
	if v.Int32() != 2 {
		t.Fatalf("expected 2, got %v", v)
	}
}

func TestIsolateCleanupReleasesInternalValues(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	base := iso.InternalRetainedValueCount()
	for i := 0; i < 100; i++ {
		if _, err := v8.NewValue(iso, "some string"); err != nil {
			t.Fatal(err)
		}
	}
	if n := iso.InternalRetainedValueCount(); n < base+100 {
		t.Fatalf("expected at least %d internal values, got %d", base+100, n)
	}

	iso.Cleanup()
	if n := iso.InternalRetainedValueCount(); n != base {
		t.Fatalf("expected %d internal values after Cleanup, got %d", base, n)
	}
}

func TestIsolateCleanupKeepsUndefinedAndNullUsable(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	iso.Cleanup()
	if !v8.Undefined(iso).IsUndefined() {
		t.Fatal("Undefined is not undefined after Cleanup")
	}
	if !v8.Null(iso).IsNull() {
		t.Fatal("Null is not null after Cleanup")
	}

	fn := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
		return v8.Undefined(info.Context().Isolate())
	})
	global := v8.NewObjectTemplate(iso)
	if err := global.Set("f", fn); err != nil {
		t.Fatal(err)
	}
	ctx := v8.NewContext(iso, global)
	defer ctx.Close()
	v, err := ctx.RunScript("f()", "undef.js")
	if err != nil {
		t.Fatal(err)
	}
	if !v.IsUndefined() {
		t.Fatalf("expected undefined, got %v", v)
	}
}

func TestIsolateCleanupReleasesUnboundScripts(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	const src = "function add(a, b) { return a + b }; add(40, 2)"
	us, err := iso.CompileUnboundScript(src, "us.js", v8.CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cache := us.CreateCodeCache()
	for i := 0; i < 9; i++ {
		if _, err := iso.CompileUnboundScript(src, "us.js", v8.CompileOptions{CachedData: cache}); err != nil {
			t.Fatal(err)
		}
	}
	if n := iso.InternalUnboundScriptCount(); n != 10 {
		t.Fatalf("expected 10 unbound scripts, got %d", n)
	}

	iso.Cleanup()
	if n := iso.InternalUnboundScriptCount(); n != 0 {
		t.Fatalf("expected 0 unbound scripts after Cleanup, got %d", n)
	}

	us, err = iso.CompileUnboundScript(src, "us.js", v8.CompileOptions{CachedData: cache})
	if err != nil {
		t.Fatal(err)
	}
	v, err := us.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.Int32() != 42 {
		t.Fatalf("expected 42, got %v", v)
	}
}

// cleanupPayload holds a pointer so that it isn't a tiny allocation: Go packs
// pointer-free objects under 16 bytes into shared 16-byte blocks, and a
// finalizer only runs once the whole block is unreachable, so it may never
// run while another goroutine's object in the block is live.
type cleanupPayload struct {
	n int
	_ *int
}

func TestIsolateCleanupKeepsGoValueReferencedByJS(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	v, err := v8.NewValue(iso, &cleanupPayload{n: 42})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctx.Global().Set("goVal", v); err != nil {
		t.Fatal(err)
	}

	ctx.Cleanup()
	iso.Cleanup()
	iso.LowMemoryNotification()
	runtime.GC()

	got, err := ctx.Global().Get("goVal")
	if err != nil {
		t.Fatal(err)
	}
	ext, ok := got.External()
	if !ok {
		t.Fatal("goVal is no longer an External after Cleanup")
	}
	if p := ext.(*cleanupPayload); p.n != 42 {
		t.Fatalf("expected payload 42, got %d", p.n)
	}
}

func TestIsolateCleanupFreesUnreferencedGoValueHandle(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	collected := make(chan struct{})
	func() {
		p := &cleanupPayload{n: 1}
		runtime.SetFinalizer(p, func(*cleanupPayload) { close(collected) })
		if _, err := v8.NewValue(iso, p); err != nil {
			t.Fatal(err)
		}
	}()

	iso.Cleanup()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		iso.LowMemoryNotification() // V8 GC -> GoValueWeakCallback deletes the cgo.Handle.
		runtime.GC()                // Go GC -> finalizer runs once the handle is gone.
		select {
		case <-collected:
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("Go value wrapped by NewValue was never released after Cleanup (cgo.Handle leak)")
}

func TestCleanupAfterTerminateExecution(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	go func() {
		time.Sleep(50 * time.Millisecond)
		iso.TerminateExecution()
	}()
	if _, err := ctx.RunScript("for (;;) {}", "loop.js"); err == nil {
		t.Fatal("expected termination error")
	}

	ctx.Cleanup()
	iso.Cleanup()
	v, err := ctx.RunScript("1 + 1", "after.js")
	if err != nil {
		t.Fatal(err)
	}
	if v.Int32() != 2 {
		t.Fatalf("expected 2, got %v", v)
	}
}

func TestCleanupWithCallbacksAndPromises(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	add := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
		args := info.Args()
		v, err := v8.NewValue(iso, args[0].Int32()+args[1].Int32())
		if err != nil {
			t.Error(err)
		}
		return v
	})
	global := v8.NewObjectTemplate(iso)
	if err := global.Set("goAdd", add); err != nil {
		t.Fatal(err)
	}
	ctx := v8.NewContext(iso, global)
	defer ctx.Close()

	ctxBase := ctx.RetainedValueCount()
	isoBase := iso.InternalRetainedValueCount()
	for round := 0; round < 3; round++ {
		// var, not let: a top-level let can't be redeclared by the next round.
		v, err := ctx.RunScript("var s = 0; for (let i = 0; i < 1000; i++) s = goAdd(s, 1); new Promise(() => {}); s", "cb.js")
		if err != nil {
			t.Fatal(err)
		}
		if v.Int32() != 1000 {
			t.Fatalf("round %d: expected 1000, got %v", round, v)
		}
		ctx.Cleanup()
		iso.Cleanup()
		if n := ctx.RetainedValueCount(); n > ctxBase {
			t.Fatalf("round %d: context retains %d values (base %d)", round, n, ctxBase)
		}
		if n := iso.InternalRetainedValueCount(); n > isoBase {
			t.Fatalf("round %d: isolate retains %d values (base %d)", round, n, isoBase)
		}
	}
}

func TestCleanupIsIdempotentAndNilSafe(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	ctx := v8.NewContext(iso)
	for i := 0; i < 3; i++ {
		ctx.Cleanup()
		iso.Cleanup()
	}
	ctx.Close()
	ctx.Cleanup() // after Close: no-op
	iso.Dispose()
	iso.Cleanup() // after Dispose: no-op
}

// finishesWithin runs f, and fails the test if it hasn't returned after d. It
// then terminates the JavaScript f is stuck in, so that the test ends.
func finishesWithin(t *testing.T, iso *v8.Isolate, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
		return
	case <-time.After(d):
	}
	t.Errorf("%s did not return within %v", what, d)
	for {
		iso.TerminateExecution()
		select {
		case <-done:
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// collectRegistryTarget makes V8 collect the target registered by setup and
// post the FinalizationRegistry's cleanup task.
func collectRegistryTarget(t *testing.T, iso *v8.Isolate, ctx *v8.Context, setup string) {
	t.Helper()
	if _, err := ctx.RunScript(setup, "registry.js"); err != nil {
		t.Fatal(err)
	}
	iso.LowMemoryNotification()
}

// V8 posts GC work (memory reducer, GC jobs, ...) and FinalizationRegistry
// cleanups to the platform's foreground task queue of the isolate, which
// Isolate.Cleanup runs. It must not run JavaScript though, as the old fork,
// which never ran these tasks, didn't: the run is done, and nothing would
// stop a callback that loops.
func TestIsolateCleanupDoesNotRunFinalizationCallbacks(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	collectRegistryTarget(t, iso, ctx, `var cleaned = 0;
var registry = new FinalizationRegistry(() => { cleaned++; });
(function () { for (let i = 0; i < 10; i++) registry.register({}, i); })();`)
	ctx.Cleanup()
	iso.Cleanup()

	v, err := ctx.RunScript("cleaned", "check.js")
	if err != nil {
		t.Fatal(err)
	}
	if v.Int32() != 0 {
		t.Fatalf("Isolate.Cleanup ran JavaScript: %d FinalizationRegistry callbacks", v.Int32())
	}
	// The isolate is usable afterwards: Cleanup leaves no termination behind.
	if v, err := ctx.RunScript("cleaned + 2", "after.js"); err != nil || v.Int32() != 2 {
		t.Fatalf("after Cleanup: %v, %v", v, err)
	}
}

// A FinalizationRegistry callback that never returns must not hang Cleanup.
func TestIsolateCleanupDoesNotHangOnLoopingFinalizationCallback(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	collectRegistryTarget(t, iso, ctx, `var registry = new FinalizationRegistry(() => { for (;;) {} });
(function () { registry.register({}, 0); })();
for (let i = 0; i < 1000; i++) new Array(1000);`)
	finishesWithin(t, iso, 20*time.Second, "Isolate.Cleanup", iso.Cleanup)

	if v, err := ctx.RunScript("1 + 1", "after.js"); err != nil || v.Int32() != 2 {
		t.Fatalf("after Cleanup: %v, %v", v, err)
	}
}

// Go functions, called directly as the FinalizationRegistry callback or from a
// JavaScript one, aren't called during Cleanup either, also when their
// Context is closed (they would get no Context).
func TestIsolateCleanupDoesNotCallGoFromTasks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, setup string
		closeCtx    bool
	}{
		{"js callback", `var r = new FinalizationRegistry(() => { goFn(); });`, false},
		{"go callback", `var r = new FinalizationRegistry(goFn);`, false},
		{"js callback, closed context", `var r = new FinalizationRegistry(() => { goFn(); });`, true},
		{"go callback, closed context", `var r = new FinalizationRegistry(goFn);`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iso := v8.NewIsolate()
			defer iso.Dispose()
			calls := 0
			global := v8.NewObjectTemplate(iso)
			if err := global.Set("goFn", v8.NewFunctionTemplate(iso, func(*v8.FunctionCallbackInfo) *v8.Value {
				calls++
				return v8.Undefined(iso)
			})); err != nil {
				t.Fatal(err)
			}
			ctx := v8.NewContext(iso, global)
			collectRegistryTarget(t, iso, ctx, tc.setup+"\n(function () { r.register({}, 1); })();")
			if tc.closeCtx {
				ctx.Close()
			} else {
				defer ctx.Close()
			}
			iso.Cleanup()
			if calls != 0 {
				t.Fatalf("Isolate.Cleanup called a Go function %d times", calls)
			}
			if !v8.Undefined(iso).IsUndefined() || !v8.Null(iso).IsNull() {
				t.Fatal("Undefined/Null unusable after Cleanup")
			}
		})
	}
}

// Context.Cleanup and Isolate.Cleanup release the values of the current call
// (its receiver, its arguments, the caller's values) when called from a
// FunctionCallback: they do nothing there.
func TestCleanupInsideFunctionCallbackIsNoop(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	var ctxBefore, ctxAfter, isoBefore, isoAfter int
	global := v8.NewObjectTemplate(iso)
	if err := global.Set("f", v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
		if _, err := v8.NewValue(iso, "internal"); err != nil {
			t.Error(err)
		}
		ctx := info.Context()
		ctxBefore, isoBefore = ctx.RetainedValueCount(), iso.InternalRetainedValueCount()
		ctx.Cleanup()
		iso.Cleanup()
		ctxAfter, isoAfter = ctx.RetainedValueCount(), iso.InternalRetainedValueCount()
		return info.Args()[0]
	})); err != nil {
		t.Fatal(err)
	}
	ctx := v8.NewContext(iso, global)
	defer ctx.Close()

	v, err := ctx.RunScript("f(41) + 1", "cb.js")
	if err != nil {
		t.Fatal(err)
	}
	if v.Int32() != 42 {
		t.Fatalf("expected 42, got %v", v)
	}
	if ctxAfter != ctxBefore {
		t.Errorf("Context.Cleanup inside a callback released values: %d -> %d", ctxBefore, ctxAfter)
	}
	if isoAfter != isoBefore {
		t.Errorf("Isolate.Cleanup inside a callback released values: %d -> %d", isoBefore, isoAfter)
	}

	// Outside a callback, both still release them.
	ctx.Cleanup()
	iso.Cleanup()
	if n := ctx.RetainedValueCount(); n != 0 {
		t.Errorf("Context.Cleanup outside a callback: %d values left", n)
	}
	if n := iso.InternalRetainedValueCount(); n >= isoBefore {
		t.Errorf("Isolate.Cleanup outside a callback: %d internal values left (%d before)", n, isoBefore)
	}
}

// pumpUntilSettled calls Isolate.Cleanup until the promises returned by setup,
// an array, are settled: they are settled by V8 tasks (wasm compilation,
// Atomics.waitAsync timeouts) that only Cleanup runs. inCleanup is set while
// Cleanup runs.
func pumpUntilSettled(t *testing.T, iso *v8.Isolate, ctx *v8.Context, setup string, inCleanup *bool) {
	t.Helper()
	v, err := ctx.RunScript(setup, "setup.js")
	if err != nil {
		t.Fatal(err)
	}
	arr, err := v.AsObject()
	if err != nil {
		t.Fatal(err)
	}
	var promises []*v8.Promise
	for i := uint32(0); ; i++ {
		e, err := arr.GetIdx(i)
		if err != nil {
			t.Fatal(err)
		}
		if e.IsUndefined() {
			break
		}
		p, err := e.AsPromise()
		if err != nil {
			t.Fatal(err)
		}
		promises = append(promises, p)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		*inCleanup = true
		iso.Cleanup()
		*inCleanup = false
		pending := 0
		for _, p := range promises {
			if p.State() == v8.Pending {
				pending++
			}
		}
		if pending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d promises still pending", pending)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A wasm compilation is rejected by a V8 task, which Cleanup runs: the Go
// PromiseRejectedCallback isn't called then.
func TestIsolateCleanupDoesNotCallPromiseRejectedCallback(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	var inCleanup bool
	calls := 0
	iso.SetPromiseRejectedCallback(func(v8.PromiseRejectMessage) {
		if inCleanup {
			calls++
		}
	})
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	pumpUntilSettled(t, iso, ctx, `[WebAssembly.compile(new Uint8Array([1, 2, 3, 4]))]`, &inCleanup)
	if calls != 0 {
		t.Fatalf("Isolate.Cleanup called the PromiseRejectedCallback %d times", calls)
	}
}

// console.log, a C++ builtin, as FinalizationRegistry callback: no
// JavaScript runs, so the termination doesn't stop it, but the inspector's Go
// handler isn't called.
func TestIsolateCleanupDoesNotCallConsoleAPIMessageHandler(t *testing.T) {
	t.Parallel()
	recorder := consoleAPIMessageRecorder{}
	iso := NewIsolateWithInspectorClient(&recorder)
	defer iso.Dispose()
	ctx := iso.NewContext()
	defer ctx.Dispose()

	collectRegistryTarget(t, iso.iso, ctx.Context, `var r = new FinalizationRegistry(console.log);
(function () { for (let i = 0; i < 3; i++) r.register({}, "held" + i); })();`)
	iso.iso.Cleanup()
	if n := len(recorder.messages); n != 0 {
		t.Fatalf("Isolate.Cleanup called the console API message handler %d times: %v", n, recorder.messages)
	}
}

// A Cleanup of another isolate, from a Go callback the pump would call, must
// not unguard the rest of the pump.
func TestNestedIsolateCleanupDuringCleanup(t *testing.T) {
	t.Parallel()
	isoA := v8.NewIsolate()
	defer isoA.Dispose()
	isoB := v8.NewIsolate()
	defer isoB.Dispose()
	var inCleanup bool
	calls := 0
	isoA.SetPromiseRejectedCallback(func(v8.PromiseRejectMessage) {
		isoB.Cleanup()
	})
	global := v8.NewObjectTemplate(isoA)
	if err := global.Set("goFn", v8.NewFunctionTemplate(isoA, func(*v8.FunctionCallbackInfo) *v8.Value {
		if inCleanup {
			calls++
		}
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	ctx := v8.NewContext(isoA, global)
	defer ctx.Close()

	// The rejection's task is posted when the background compilation fails,
	// before the GC below posts the FinalizationRegistry's: it runs first.
	if _, err := ctx.RunScript(`WebAssembly.compile(new Uint8Array([1, 2, 3, 4]));
var r = new FinalizationRegistry(goFn);
(function () { r.register({}, 1); })();`, "setup.js"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	isoA.LowMemoryNotification()
	inCleanup = true
	isoA.Cleanup()
	inCleanup = false
	if calls != 0 {
		t.Fatalf("Isolate.Cleanup called a Go function %d times", calls)
	}
}

// Promises settled by the tasks Cleanup runs (Atomics.waitAsync timeouts,
// wasm compilations) queue their reactions as microtasks: Cleanup drops them,
// rather than leaving them to run at the end of the next script.
func TestIsolateCleanupDropsReactionsOfPumpedTasks(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	var inCleanup bool
	calls := 0
	global := v8.NewObjectTemplate(iso)
	if err := global.Set("goFn", v8.NewFunctionTemplate(iso, func(*v8.FunctionCallbackInfo) *v8.Value {
		calls++
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	ctx := v8.NewContext(iso, global)
	defer ctx.Close()

	pumpUntilSettled(t, iso, ctx, `var run = 1, log = [];
var waited = Atomics.waitAsync(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 1).value;
waited.then(() => { log.push("waitAsync during run " + run); });
waited.then(goFn);
var rejected = WebAssembly.compile(new Uint8Array([1, 2, 3, 4]));
rejected.catch(() => { log.push("wasm catch during run " + run); });
var compiled = WebAssembly.compile(new Uint8Array([0, 97, 115, 109, 1, 0, 0, 0]));
compiled.then(() => { log.push("wasm then during run " + run); });
compiled.then(goFn);
[waited, rejected, compiled]`, &inCleanup)
	ctx.Cleanup()

	if _, err := ctx.RunScript("run = 2; 0", "run2.js"); err != nil {
		t.Fatal(err)
	}
	ctx.PerformMicrotaskCheckpoint()
	v, err := ctx.RunScript("JSON.stringify(log)", "log.js")
	if err != nil {
		t.Fatal(err)
	}
	if v.String() != "[]" {
		t.Errorf("reactions ran after Isolate.Cleanup: %s", v)
	}
	if calls != 0 {
		t.Errorf("Go reactions ran %d times after Isolate.Cleanup", calls)
	}
}

func TestRetainedUnboundScriptOutlivesCleanup(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	const src = "function add(a, b) { return a + b }; add(40, 2)"
	us, err := iso.CompileUnboundScript(src, "kept.js", v8.CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	us.Retain()
	for i := 0; i < 5; i++ {
		if _, err := iso.CompileUnboundScript(src, "dropped.js", v8.CompileOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := iso.InternalUnboundScriptCount(); n != 6 {
		t.Fatalf("expected 6 unbound scripts, got %d", n)
	}

	for i := 0; i < 3; i++ {
		iso.Cleanup()
		if n := iso.InternalUnboundScriptCount(); n != 1 {
			t.Fatalf("expected the retained script alone after Cleanup, got %d", n)
		}
		ctx := v8.NewContext(iso)
		v, err := us.Run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if v.Int32() != 42 {
			t.Fatalf("expected 42, got %v", v)
		}
		ctx.Cleanup()
		ctx.Close()
	}

	us.Release()
	if n := iso.InternalUnboundScriptCount(); n != 0 {
		t.Fatalf("expected 0 unbound scripts after Release, got %d", n)
	}
	us.Release() // a second Release does nothing
}

func TestReleaseOfScriptNotRetainedDoesNothing(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	us, err := iso.CompileUnboundScript("1 + 1", "plain.js", v8.CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	us.Release()
	if n := iso.InternalUnboundScriptCount(); n != 1 {
		t.Fatalf("expected the script to stay until Cleanup, got %d", n)
	}
	v, err := us.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.Int32() != 2 {
		t.Fatalf("expected 2, got %v", v)
	}
	iso.Cleanup()
	if n := iso.InternalUnboundScriptCount(); n != 0 {
		t.Fatalf("expected 0 unbound scripts after Cleanup, got %d", n)
	}
}

// Dispose frees the retained scripts; a script allocated afterwards, maybe at
// the same address, is freed by Cleanup as any other.
func TestDisposeFreesRetainedUnboundScripts(t *testing.T) {
	t.Parallel()
	for round := 0; round < 20; round++ {
		iso := v8.NewIsolate()
		for i := 0; i < 5; i++ {
			us, err := iso.CompileUnboundScript("1", "kept.js", v8.CompileOptions{})
			if err != nil {
				t.Fatal(err)
			}
			us.Retain()
		}
		iso.Dispose()

		iso = v8.NewIsolate()
		for i := 0; i < 20; i++ {
			if _, err := iso.CompileUnboundScript("2", "new.js", v8.CompileOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		iso.Cleanup()
		if n := iso.InternalUnboundScriptCount(); n != 0 {
			t.Fatalf("round %d: expected 0 unbound scripts after Cleanup, got %d", round, n)
		}
		iso.Dispose()
	}
}

// A script freed by Cleanup may have the address of a script of another
// isolate: Retain and Release on it must leave that script alone.
func TestStaleScriptLeavesAnotherIsolateAlone(t *testing.T) {
	a := v8.NewIsolate()
	defer a.Dispose()
	b := v8.NewIsolate()
	defer b.Dispose()

	var stale []*v8.UnboundScript
	freed := map[uintptr]bool{}
	for i := 0; i < 20; i++ {
		us, err := a.CompileUnboundScript("1", "a.js", v8.CompileOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stale = append(stale, us)
		freed[us.Addr()] = true
	}
	a.Cleanup()

	var reused *v8.UnboundScript
	for i := 0; i < 200 && reused == nil; i++ {
		us, err := b.CompileUnboundScript("40 + 2", "b.js", v8.CompileOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if freed[us.Addr()] {
			reused = us
		}
	}
	if reused == nil {
		t.Skip("no script of b got the address of a freed script of a")
	}
	reused.Retain()

	for _, us := range stale {
		us.Retain()
		us.Release()
	}
	b.Cleanup()
	if n := b.InternalUnboundScriptCount(); n != 1 {
		t.Fatalf("expected the retained script of b alone after Cleanup, got %d", n)
	}
	ctx := v8.NewContext(b)
	defer ctx.Close()
	v, err := reused.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.Int32() != 42 {
		t.Fatalf("expected 42, got %v", v)
	}
	reused.Release()
	if n := b.InternalUnboundScriptCount(); n != 0 {
		t.Fatalf("expected 0 unbound scripts after Release, got %d", n)
	}
}
