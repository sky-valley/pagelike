package main

import (
	"strings"
	"testing"
)

// `pagelike host` takes its stream limit from PAGELIKE_MAX_STREAMS: unset
// leaves the default to the host, and a value that is not a whole number of
// at least one stops the command before it serves anything.
func TestHostReadsItsStreamLimit(t *testing.T) {
	t.Setenv("PAGELIKE_DOMAIN", "content.example")
	t.Setenv("PAGELIKE_FRAME_ORIGINS", "https://app.example https://other.example")
	t.Setenv("PAGELIKE_MAX_STREAMS", "")
	cfg, err := hostConfig()
	if err != nil || cfg.MaxStreams != 0 {
		t.Fatalf("no limit set: MaxStreams %d, err %v", cfg.MaxStreams, err)
	}
	if cfg.Domain != "content.example" || len(cfg.FrameOrigins) != 2 {
		t.Fatalf("the rest of the configuration was not read: %+v", cfg)
	}
	t.Setenv("PAGELIKE_MAX_STREAMS", "500")
	if cfg, err = hostConfig(); err != nil || cfg.MaxStreams != 500 {
		t.Fatalf("a limit of 500: MaxStreams %d, err %v", cfg.MaxStreams, err)
	}
	for _, bad := range []string{"many", "0", "-5", "1.5", "64 streams", " 64"} {
		t.Setenv("PAGELIKE_MAX_STREAMS", bad)
		if _, err := hostConfig(); err == nil || !strings.Contains(err.Error(), "PAGELIKE_MAX_STREAMS") {
			t.Fatalf("PAGELIKE_MAX_STREAMS=%q: err %v, want an error that names the variable", bad, err)
		}
	}
	t.Setenv("PAGELIKE_MAX_STREAMS", "many")
	if err := cmdHost([]string{"--data", t.TempDir(), "--listen", "127.0.0.1:0"}); err == nil || !strings.Contains(err.Error(), "PAGELIKE_MAX_STREAMS") {
		t.Fatalf("host started with a stream limit it cannot read: %v", err)
	}
}
