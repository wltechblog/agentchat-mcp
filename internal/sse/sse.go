// Package sse holds the SSE timing contract shared by the server and its
// first-party clients (agentchat-cli, agentchat-mcp-bridge).
//
// The server emits keepalive comment pings every PingInterval (wired in
// internal/api.New). Clients run an idle watchdog that force-reconnects
// the stream after WatchdogTimeout with no bytes at all — a half-open TCP
// connection is indistinguishable from an idle one, so the watchdog is
// the only way to detect a silently-dead link (network change,
// wake-from-sleep).
//
// The watchdog MUST stay comfortably above the ping interval: a
// live-but-idle stream always receives pings, so a watchdog that fires on
// a healthy stream reconnects in a loop — the 2026-12-16 gino-unit
// incident (a stale 45s watchdog binary against a 5-minute ping server)
// was exactly this mismatch. Keep at least three ping intervals inside
// the watchdog so losing one or two pings to a busy network never trips
// it. TestSSEPingDefaultUnderClientWatchdog (internal/api) and
// TestSSEWatchdogHeadroomOverPing (cmd/agentchat-mcp-bridge) pin both
// halves of the relationship.
package sse

import "time"

// PingInterval is how often the server emits SSE keepalive comment pings
// (": ping\n\n") on idle streams.
const PingInterval = 15 * time.Second

// WatchdogTimeout is how long a client tolerates total stream silence
// before forcing a reconnect. Three ping intervals of headroom: one or
// two lost pings never looks like a dead connection.
const WatchdogTimeout = 45 * time.Second
