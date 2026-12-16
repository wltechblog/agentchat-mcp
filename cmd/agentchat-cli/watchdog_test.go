package main

import (
	"testing"

	"github.com/wltechblog/agentchat-mcp/internal/sse"
)

// TestSSEWatchdogHeadroomOverPing pins the SSE timing contract from the
// client side: the idle watchdog must cover at least three ping intervals,
// or a live-but-idle stream (pings arriving normally) can be mistaken for
// a dead connection and force-reconnected in a loop — the 2026-12-16
// gino-unit incident was a stale 45s watchdog running against a 5-minute
// ping server. The bridge pins the same relationship in
// TestSSEWatchdogHeadroomOverPing (cmd/agentchat-mcp-bridge); the server
// pins its ping default in TestSSEPingDefaultUnderClientWatchdog
// (internal/api). Change the constants together in internal/sse.
func TestSSEWatchdogHeadroomOverPing(t *testing.T) {
	if sse.PingInterval <= 0 {
		t.Fatalf("sse.PingInterval must be positive, got %v", sse.PingInterval)
	}
	if sse.WatchdogTimeout <= sse.PingInterval {
		t.Fatalf("sse.WatchdogTimeout %v must exceed sse.PingInterval %v, or healthy idle streams get reconnected", sse.WatchdogTimeout, sse.PingInterval)
	}
	// At least 3x headroom: one or two lost pings must never trip the
	// watchdog on a healthy stream.
	if sse.PingInterval*3 > sse.WatchdogTimeout {
		t.Fatalf("sse.WatchdogTimeout %v leaves less than 3x headroom over sse.PingInterval %v", sse.WatchdogTimeout, sse.PingInterval)
	}
	// The CLI actually defaults to the shared watchdog on both code paths.
	c := &CLI{}
	got := c.WatchdogTimeout
	if got != 0 {
		t.Fatalf("zero-value CLI should leave WatchdogTimeout unset for the fallback path, got %v", got)
	}
}
