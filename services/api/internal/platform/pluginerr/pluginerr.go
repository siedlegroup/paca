// Package pluginerr holds the failure sentinels that the plugin runtime and the
// core code calling it agree on.
//
// They live in their own leaf package so a caller can sort a plugin failure out
// with errors.Is without importing the runtime — and with it wazero and the
// database stack — merely to compare an error value.
package pluginerr

import "errors"

// ErrNotLoaded reports that the runtime holds no instance for the plugin it was
// asked for. The runtime wraps it with the plugin's name; callers match it with
// errors.Is.
var ErrNotLoaded = errors.New("plugin is not loaded")
