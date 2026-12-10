package plugin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/Paca-AI/api/internal/platform/pluginerr"
)

func TestParseInternalResponse(t *testing.T) {
	// The SDK serialises Response as {"status":…,"headers":…,"body":<base64 bytes>}.
	status, body, err := parseInternalResponse([]byte(`{"status":404,"headers":{"Content-Type":"application/json"},"body":"eyJvayI6ZmFsc2V9"}`))
	if err != nil || status != 404 || string(body) != `{"ok":false}` {
		t.Fatalf("status=%d body=%q err=%v", status, body, err)
	}
	if status, _, _ := parseInternalResponse([]byte(`{"body":""}`)); status != 200 {
		t.Errorf("a missing status means 200, got %d", status)
	}
	if _, _, err := parseInternalResponse([]byte(`not json`)); err == nil {
		t.Error("garbage must be an error")
	}
}

// TestCallInternal_UnknownPluginWrapsNotLoaded pins the seam the git provider
// client classifies on: a plugin the runtime does not hold fails with
// pluginerr.ErrNotLoaded reachable through errors.Is, so a caller never has to
// match the error's wording.
func TestCallInternal_UnknownPluginWrapsNotLoaded(t *testing.T) {
	rt := NewRuntime(nil, HostServices{}, ResourceLimits{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, _, err := rt.CallInternal(context.Background(), "com.paca.not-installed", "POST", "/_git/describe", []byte(`{}`))
	if err == nil {
		t.Fatal("want an error for a plugin the runtime does not hold")
	}
	if !errors.Is(err, pluginerr.ErrNotLoaded) {
		t.Fatalf("want pluginerr.ErrNotLoaded, got %v", err)
	}
}
