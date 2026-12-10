// Command trapplugin is a WASI-reactor fixture whose allocator can be made to
// trap, reproducing the shape of the failure recorded on PE-534:
//
//	plugin "com.paca.github": write HandleRequest payload: plugin: malloc failed: wasm error: unreachable
//
// poisonplugin cannot produce it: its bump allocator is uint32 arithmetic that
// wraps harmlessly, and an out-of-bounds write is caught by wazero's own bounds
// check (repaired by the per-call ResetAllocator). Here SetTrap(1) makes the
// next paca_malloc trap, which leaves the module unusable -- no reset can
// repair it, so the instance must be replaced.
//
// Test-only fixture: built by runtime_recycle_test.go, never committed as a
// binary.
package main

var offset uint32 = 4096
var trapNext uint32

//go:wasmexport paca_malloc
func malloc(size uint32) uint32 {
	if trapNext != 0 {
		trapNext = 0
		panic("simulated allocator trap")
	}
	ptr := offset
	offset += size
	return ptr
}

//go:wasmexport ResetAllocator
func resetAllocator() {
	offset = 4096
}

//go:wasmexport SetTrap
func setTrap(on uint32) {
	trapNext = on
}

//go:wasmexport HandleRequest
func handleRequest(ptr uint32, length uint32) uint64 {
	return 0
}

//go:wasmexport HandleEvent
func handleEvent(topicPtr, topicLen, payloadPtr, payloadLen uint32) {
}

func main() {}
