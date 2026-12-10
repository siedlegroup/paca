// Command trapplugin is a WASI-reactor fixture whose allocator can be made to
// trap, reproducing the shape of the failure recorded on PE-534:
//
//	plugin "com.paca.github": write HandleRequest payload: plugin: malloc failed: wasm error: unreachable
//
// poisonplugin cannot produce it: its bump allocator is uint32 arithmetic that
// wraps harmlessly, and an out-of-bounds write is caught by wazero's own
// bounds check (repaired by the per-call ResetAllocator). Here SetTrap(1) makes
// the next paca_malloc trap, which leaves the module unusable -- no reset can
// repair it, so the instance must be replaced.
//
// Rebuild after editing with:
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o ../trap.wasm .
package main

var offset uint32 = 4096
var trapNext uint32

// spin is how many loops HandleRequest runs before returning, so a test can
// make a call outlast a deliberately tiny MaxCallDuration.
var spin uint32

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

//go:wasmexport SetSpin
func setSpin(n uint32) {
	spin = n
}

var sink uint32

//go:wasmexport HandleRequest
func handleRequest(ptr uint32, length uint32) uint64 {
	// The bound comes from a package var the host sets, so the loop cannot be
	// folded at compile time.
	n := spin
	x := sink
	for j := uint32(0); j < n; j++ {
		x = x*2654435761 + j ^ (x >> 13)
	}
	sink = x
	return 0
}

//go:wasmexport HandleEvent
func handleEvent(topicPtr uint32, topicLen uint32, payloadPtr uint32, payloadLen uint32) {
}

func main() {}
