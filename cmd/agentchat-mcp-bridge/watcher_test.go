package main

import (
	"testing"

	"github.com/wltechblog/agentchat-mcp/internal/sse"
)

// TestSSEWatchdogHeadroomOverPing pins the SSE timing contract from the
// bridge side: the idle watchdog must cover at least three ping intervals,
// or a live-but-idle stream (pings arriving normally) is mistaken for a
// dead connection and force-reconnected in a loop. The 2026-12-16 gino-unit
// incident was a stale 45s watchdog running against a 5-minute ping server;
// 0aa1263 then left the watchdog at 10 minutes while the ping came back
// down to 15s, hiding dead links for minutes. sseWatchdogTimeout now derives
// from sse.WatchdogTimeout so the pair moves together. The CLI pins the same
// relationship (cmd/agentchat-cli/watchdog_test.go); the server pins its
// ping default (internal/api TestSSEPingDefaultUnderClientWatchdog).
func TestSSEWatchdogHeadroomOverPing(t *testing.T) {
	if sseWatchdogTimeout != sse.WatchdogTimeout {
		t.Fatalf("sseWatchdogTimeout %v must derive from sse.WatchdogTimeout %v so the client watchdog and server ping stay in contract", sseWatchdogTimeout, sse.WatchdogTimeout)
	}
	if sse.WatchdogTimeout <= sse.PingInterval {
		t.Fatalf("sse.WatchdogTimeout %v must exceed sse.PingInterval %v, or healthy idle streams get reconnected", sse.WatchdogTimeout, sse.PingInterval)
	}
	// At least 3x headroom: one or two lost pings must never trip the
	// watchdog on a healthy stream.
	if sse.PingInterval*3 > sse.WatchdogTimeout {
		t.Fatalf("sse.WatchdogTimeout %v leaves less than 3x headroom over sse.PingInterval %v", sse.WatchdogTimeout, sse.PingInterval)
	}
	// Watchdog granularity: the ticker must check well inside the timeout,
	// or detection of a dead stream is delayed arbitrarily.
	if sseWatchdogTick >= sseWatchdogTimeout {
		t.Fatalf("sseWatchdogTick %v must stay below sseWatchdogTimeout %v", sseWatchdogTick, sseWatchdogTimeout)
	}
}
