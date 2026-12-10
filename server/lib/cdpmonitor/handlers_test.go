package cdpmonitor

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kernel/kernel-images/server/lib/events"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConsoleEvents(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()

	_, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	t.Run("console_log", func(t *testing.T) {
		srv.sendToMonitor(t, map[string]any{
			"method": "Runtime.consoleAPICalled",
			"params": map[string]any{
				"type": "log",
				"args": []any{map[string]any{"type": "string", "value": "hello world"}},
			},
		})
		ev := ec.waitFor(t, "console_log", 2*time.Second)
		assert.Equal(t, events.Console, ev.Category)
		assert.Equal(t, oapi.Cdp, ev.Source.Kind)
		assert.Equal(t, "Runtime.consoleAPICalled", *ev.Source.Event)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "log", data["level"])
		assert.Equal(t, "hello world", data["text"])
	})

	t.Run("exception_thrown", func(t *testing.T) {
		srv.sendToMonitor(t, map[string]any{
			"method": "Runtime.exceptionThrown",
			"params": map[string]any{
				"timestamp": 1234.5,
				"exceptionDetails": map[string]any{
					"text":         "Uncaught TypeError",
					"lineNumber":   42,
					"columnNumber": 7,
					"url":          "https://example.com/app.js",
				},
			},
		})
		ev := ec.waitFor(t, "console_error", 2*time.Second)
		assert.Equal(t, events.Console, ev.Category)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "Uncaught TypeError", data["text"])
		assert.Equal(t, float64(42), data["line"])
	})

	t.Run("exception_thrown_appends_message_to_text", func(t *testing.T) {
		cp := ec.checkpoint()
		srv.sendToMonitor(t, map[string]any{
			"method": "Runtime.exceptionThrown",
			"params": map[string]any{
				"timestamp": 1234.5,
				"exceptionDetails": map[string]any{
					"text": "Uncaught",
					"exception": map[string]any{
						"className":   "Error",
						"description": "Error: boom\n    at <anonymous>:1:7",
					},
				},
			},
		})
		ev := ec.waitForNew(t, "console_error", cp, 2*time.Second)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "Uncaught Error: boom", data["text"])
	})

	t.Run("non_string_args", func(t *testing.T) {
		cp := ec.checkpoint()
		srv.sendToMonitor(t, map[string]any{
			"method": "Runtime.consoleAPICalled",
			"params": map[string]any{
				"type": "log",
				"args": []any{
					map[string]any{"type": "number", "value": 42},
					map[string]any{"type": "object", "value": map[string]any{"key": "val"}},
					map[string]any{"type": "undefined"},
				},
			},
		})
		ev := ec.waitForNew(t, "console_log", cp, 2*time.Second)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		args := data["args"].([]any)
		assert.Equal(t, "42", args[0])
		assert.Contains(t, args[1], "key")
		assert.Equal(t, "undefined", args[2])
	})
}

func TestNetworkEvents(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()

	var getBodyCalled atomic.Bool
	responder := func(msg cdpMessage) any {
		if msg.Method == "Network.getResponseBody" {
			getBodyCalled.Store(true)
			return map[string]any{
				"id":     msg.ID,
				"result": map[string]any{"body": `{"ok":true}`, "base64Encoded": false},
			}
		}
		return nil
	}
	_, ec, cleanup := startMonitor(t, srv, responder)
	defer cleanup()

	t.Run("request_and_response", func(t *testing.T) {
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.requestWillBeSent",
			"params": map[string]any{
				"requestId": "req-001",
				"type":      "XHR",
				"request": map[string]any{
					"method":  "POST",
					"url":     "https://api.example.com/data",
					"headers": map[string]any{"Content-Type": "application/json"},
				},
				"initiator": map[string]any{"type": "script"},
			},
		})
		ev := ec.waitFor(t, "network_request", 2*time.Second)
		assert.Equal(t, events.Network, ev.Category)
		assert.Equal(t, "Network.requestWillBeSent", *ev.Source.Event)

		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "POST", data["method"])
		assert.Equal(t, "https://api.example.com/data", data["url"])
		assert.Equal(t, "XHR", data["resource_type"], "resource_type must be populated from PDL 'type' wire field")

		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived",
			"params": map[string]any{
				"requestId": "req-001",
				"response": map[string]any{
					"status": 200, "statusText": "OK",
					"headers": map[string]any{"Content-Type": "application/json"}, "mimeType": "application/json",
				},
			},
		})
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.loadingFinished",
			"params": map[string]any{"requestId": "req-001"},
		})

		ev2 := ec.waitFor(t, "network_response", 3*time.Second)
		assert.Equal(t, "Network.loadingFinished", *ev2.Source.Event)
		var data2 map[string]any
		require.NoError(t, json.Unmarshal(ev2.Data, &data2))
		assert.Equal(t, float64(200), data2["status"])
		assert.NotEmpty(t, data2["body"])
	})

	t.Run("loading_failed", func(t *testing.T) {
		cp := ec.checkpoint()
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.requestWillBeSent",
			"params": map[string]any{
				"requestId": "req-002",
				"request":   map[string]any{"method": "GET", "url": "https://fail.example.com/"},
			},
		})
		ec.waitForNew(t, "network_request", cp, 2*time.Second)

		srv.sendToMonitor(t, map[string]any{
			"method": "Network.loadingFailed",
			"params": map[string]any{
				"requestId": "req-002",
				"errorText": "net::ERR_CONNECTION_REFUSED",
				"canceled":  false,
			},
		})
		ev := ec.waitFor(t, "network_loading_failed", 2*time.Second)
		assert.Equal(t, events.Network, ev.Category)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "net::ERR_CONNECTION_REFUSED", data["error_text"])
	})

	t.Run("binary_resource_skips_body", func(t *testing.T) {
		getBodyCalled.Store(false)
		cp := ec.checkpoint()
		// Use PDL wire key "type" (not "resourceType") — Chrome emits ResourceType
		// under "type" for Network.requestWillBeSent.
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.requestWillBeSent",
			"params": map[string]any{
				"requestId": "img-001",
				"type":      "Image",
				"request":   map[string]any{"method": "GET", "url": "https://example.com/photo.png"},
			},
		})
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived",
			"params": map[string]any{
				"requestId": "img-001",
				"response":  map[string]any{"status": 200, "statusText": "OK", "headers": map[string]any{}, "mimeType": "image/png"},
			},
		})
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.loadingFinished",
			"params": map[string]any{"requestId": "img-001"},
		})

		ev := ec.waitForNew(t, "network_response", cp, 3*time.Second)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Nil(t, data["body"], "binary resource should not have body field")
		assert.False(t, getBodyCalled.Load(), "should not call getResponseBody for images")
	})

	t.Run("proxy_error_branded_response", func(t *testing.T) {
		cp := ec.checkpoint()
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.requestWillBeSent",
			"params": map[string]any{
				"requestId": "req-proxy",
				"request":   map[string]any{"method": "GET", "url": "https://blocked.example.com/"},
			},
		})
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived",
			"params": map[string]any{
				"requestId": "req-proxy",
				"response": map[string]any{
					"status": 502, "statusText": "Bad Gateway",
					"headers":  map[string]any{"X-Kernel-Proxy-Error": "provider_blacklisted"},
					"mimeType": "text/html",
				},
			},
		})
		ev := ec.waitForNew(t, "proxy_error", cp, 2*time.Second)
		assert.Equal(t, events.Network, ev.Category)
		assert.Equal(t, "Network.responseReceived", *ev.Source.Event)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "provider_blacklisted", data["code"])
		assert.NotContains(t, data, "raw_code")
		assert.Equal(t, float64(502), data["status"])
		assert.Equal(t, "GET", data["method"])
		assert.Equal(t, "https://blocked.example.com/", data["url"])
	})

	t.Run("proxy_error_network_policy_denied", func(t *testing.T) {
		cp := ec.checkpoint()
		// A website's own 403 carries no header and must not be classified; the
		// branded 403 that follows is the positive anchor.
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived",
			"params": map[string]any{
				"requestId": "req-site-403",
				"response": map[string]any{
					"status": 403, "statusText": "Forbidden",
					"headers":  map[string]any{"Content-Type": "text/html"},
					"mimeType": "text/html",
				},
			},
		})
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.requestWillBeSent",
			"params": map[string]any{
				"requestId": "req-denied",
				"request":   map[string]any{"method": "GET", "url": "https://unlisted.example.com/"},
			},
		})
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived",
			"params": map[string]any{
				"requestId": "req-denied",
				"response": map[string]any{
					"status": 403, "statusText": "Forbidden",
					"headers":  map[string]any{"X-Kernel-Proxy-Error": "network_policy_denied"},
					"mimeType": "text/html",
				},
			},
		})
		ev := ec.waitForNew(t, "proxy_error", cp, 2*time.Second)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "network_policy_denied", data["code"])
		assert.NotContains(t, data, "raw_code")
		assert.Equal(t, float64(403), data["status"])
		assert.Equal(t, "https://unlisted.example.com/", data["url"])
		ec.mu.Lock()
		defer ec.mu.Unlock()
		count := 0
		for _, ev := range ec.events[cp:] {
			if ev.Type == EventProxyError {
				count++
			}
		}
		assert.Equal(t, 1, count, "a 403 without the header must not emit proxy_error")
	})

	t.Run("proxy_error_untracked_request", func(t *testing.T) {
		cp := ec.checkpoint()
		// No prior Network.requestWillBeSent, so the request is untracked. The
		// context must still be populated from the responseReceived params.
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived",
			"params": map[string]any{
				"requestId": "req-untracked",
				"type":      "Document",
				"frameId":   "frame-untracked",
				"loaderId":  "loader-untracked",
				"response": map[string]any{
					"status": 502, "statusText": "Bad Gateway",
					"headers":  map[string]any{"X-Kernel-Proxy-Error": "provider_unreachable"},
					"mimeType": "text/html",
				},
			},
		})
		ev := ec.waitForNew(t, "proxy_error", cp, 2*time.Second)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "provider_unreachable", data["code"])
		assert.Equal(t, "frame-untracked", data["frame_id"])
		assert.Equal(t, "loader-untracked", data["loader_id"])
		assert.Equal(t, "Document", data["resource_type"])
	})

	t.Run("proxy_error_gate_other_status", func(t *testing.T) {
		cp := ec.checkpoint()
		// Another status carrying the header must not be classified, even with
		// a valid code; the following genuine 502 is the positive anchor.
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived",
			"params": map[string]any{
				"requestId": "req-404",
				"response": map[string]any{
					"status": 404, "statusText": "Not Found",
					"headers":  map[string]any{"X-Kernel-Proxy-Error": "provider_blacklisted"},
					"mimeType": "text/html",
				},
			},
		})
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived",
			"params": map[string]any{
				"requestId": "req-502",
				"response": map[string]any{
					"status": 502, "statusText": "Bad Gateway",
					"headers":  map[string]any{"X-Kernel-Proxy-Error": "proxy_unavailable"},
					"mimeType": "text/html",
				},
			},
		})
		ec.waitForNew(t, "proxy_error", cp, 2*time.Second)
		ec.mu.Lock()
		defer ec.mu.Unlock()
		count := 0
		for _, ev := range ec.events[cp:] {
			if ev.Type == EventProxyError {
				count++
			}
		}
		assert.Equal(t, 1, count, "a status other than 502 or 403 must not emit proxy_error")
	})

	t.Run("proxy_error_unknown_code_reported_as_unknown", func(t *testing.T) {
		tests := []struct {
			name, header, rawCode, resourceType string
		}{
			{name: "unrecognized value", header: "Made-Up Code", rawCode: "made_up_code", resourceType: "Script"},
			{name: "sentinel text", header: "unknown", rawCode: "unknown", resourceType: "Image"},
			{name: "empty value", header: "", rawCode: "", resourceType: "Font"},
			{name: "combined duplicate values", header: "future_one\nfuture_two", rawCode: "future_one_future_two", resourceType: "Media"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cp := ec.checkpoint()
				srv.sendToMonitor(t, map[string]any{
					"method": "Network.responseReceived",
					"params": map[string]any{
						"requestId": "req-unknown-" + tt.resourceType,
						"type":      tt.resourceType,
						"response": map[string]any{
							"status": 502, "statusText": "Bad Gateway",
							"headers":  map[string]any{"X-Kernel-Proxy-Error": tt.header},
							"mimeType": "text/html",
						},
					},
				})
				ev := ec.waitForNew(t, "proxy_error", cp, 2*time.Second)
				var data map[string]any
				require.NoError(t, json.Unmarshal(ev.Data, &data))
				assert.Equal(t, "unknown", data["code"])
				assert.Equal(t, tt.rawCode, data["raw_code"])
			})
		}
	})
}

func TestProxyErrorUnknownCodesShareRateLimit(t *testing.T) {
	collector := newEventCollector()
	monitor := New(newTestUpstream(""), collector.publishFn(), 0, discardLogger, nil)
	monitor.publishProxyError(time.Now(), oapi.BrowserEventSource{Kind: oapi.Cdp}, targetInfo{}, "sess", "req-a", "future_a", 502, 0, "GET", "Document", nil, nil, nil)
	monitor.publishProxyError(time.Now(), oapi.BrowserEventSource{Kind: oapi.Cdp}, targetInfo{}, "sess", "req-b", "future_b", 502, 0, "GET", "Document", nil, nil, nil)

	collector.mu.Lock()
	defer collector.mu.Unlock()
	var proxyErrors []events.Event
	for _, event := range collector.events {
		if event.Type == EventProxyError {
			proxyErrors = append(proxyErrors, event)
		}
	}
	require.Equal(t, 1, len(proxyErrors))
	var data map[string]any
	require.NoError(t, json.Unmarshal(proxyErrors[0].Data, &data))
	assert.Equal(t, "unknown", data["code"])
	assert.Equal(t, "future_a", data["raw_code"])
}

// TestProxyErrorRateLimit exercises the per-session+code limiter
// deterministically, without timing sleeps.
func TestProxyErrorRateLimit(t *testing.T) {
	m := &Monitor{proxyLastEmit: make(map[string]time.Time), log: discardLogger}
	const interval = proxyErrorMinInterval

	// Valid code: first emit allowed, repeat within the interval dropped,
	// different codes, sessions, and resource types unaffected.
	require.False(t, m.proxyErrorRateLimited("sess", "provider_blacklisted", "Document"))
	require.True(t, m.proxyErrorRateLimited("sess", "provider_blacklisted", "Document"), "same session+code+resource within interval must be dropped")
	require.False(t, m.proxyErrorRateLimited("sess", "provider_unreachable", "Document"), "different code must be allowed")
	require.False(t, m.proxyErrorRateLimited("sess", "provider_rejected", "Document"), "provider rejection code must be allowed")
	require.False(t, m.proxyErrorRateLimited("sess", "origin_tls_timeout", "Document"), "origin TLS timeout code must be allowed")
	require.False(t, m.proxyErrorRateLimited("sess2", "provider_blacklisted", "Document"), "different session must be allowed")
	require.False(t, m.proxyErrorRateLimited("sess", "provider_blacklisted", "Script"), "different resource type must be allowed")

	// After the interval elapses the slot reopens.
	m.proxyRateMu.Lock()
	m.proxyLastEmit["sess:provider_blacklisted:Document"] = time.Now().Add(-2 * interval)
	m.proxyRateMu.Unlock()
	require.False(t, m.proxyErrorRateLimited("sess", "provider_blacklisted", "Document"), "after interval must be allowed")

	// Header values outside the enum are published as unknown, so they share one
	// slot per session+resource_type and cannot grow the map with header text.
	require.False(t, m.proxyErrorRateLimited("sess", proxyErrorUnknownCode, "Document"))
	require.True(t, m.proxyErrorRateLimited("sess", proxyErrorUnknownCode, "Document"), "unknown codes share a single slot within the interval")
}

func TestProxyErrorClassifiers(t *testing.T) {
	t.Run("header", func(t *testing.T) {
		code, ok := proxyErrorCode(json.RawMessage(`{"x-kernel-proxy-error":"provider_blacklisted","Content-Type":"text/html"}`))
		assert.True(t, ok)
		assert.Equal(t, "provider_blacklisted", code)

		// header lookup is case-insensitive
		code, ok = proxyErrorCode(json.RawMessage(`{"X-Kernel-Proxy-Error":"provider_unreachable"}`))
		assert.True(t, ok)
		assert.Equal(t, "provider_unreachable", code)
	})
	t.Run("header_absent", func(t *testing.T) {
		_, ok := proxyErrorCode(json.RawMessage(`{"Content-Type":"text/html"}`))
		assert.False(t, ok)
		_, ok = proxyErrorCode(nil)
		assert.False(t, ok)
	})
}

func TestPageEvents(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()

	_, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	// Attach a page target first so computedState exists for nav context.
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId": "sess-page",
			"targetInfo": map[string]any{
				"targetId": "target-page", "type": "page",
				"url": "about:blank", "attached": true,
			},
			"waitingForDebugger": false,
		},
	})
	ec.waitFor(t, "page_tab_opened", 2*time.Second)

	srv.sendToMonitor(t, map[string]any{
		"method": "Page.frameNavigated", "sessionId": "sess-page",
		"params": map[string]any{
			"frame": map[string]any{
				"id": "frame-1", "url": "https://example.com/page",
				"loaderId": "loader-1",
			},
		},
	})
	ev := ec.waitFor(t, "page_navigation", 2*time.Second)
	assert.Equal(t, events.Page, ev.Category)
	assert.Equal(t, "Page.frameNavigated", *ev.Source.Event)
	var data map[string]any
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	assert.Equal(t, "https://example.com/page", data["url"])

	srv.sendToMonitor(t, map[string]any{
		"method": "Page.domContentEventFired", "sessionId": "sess-page",
		"params": map[string]any{"timestamp": 1000.0},
	})
	ev2 := ec.waitFor(t, "page_dom_content_loaded", 2*time.Second)
	assert.Equal(t, events.Page, ev2.Category)
	var data2 map[string]any
	require.NoError(t, json.Unmarshal(ev2.Data, &data2))
	assert.Equal(t, float64(1000.0), data2["cdp_timestamp"])
	assert.Equal(t, "loader-1", data2["loader_id"])
	assert.Equal(t, "https://example.com/page", data2["url"])

	srv.sendToMonitor(t, map[string]any{
		"method": "Page.loadEventFired", "sessionId": "sess-page",
		"params": map[string]any{"timestamp": 1001.0},
	})
	ev3 := ec.waitFor(t, "page_load", 2*time.Second)
	assert.Equal(t, events.Page, ev3.Category)
	var data3 map[string]any
	require.NoError(t, json.Unmarshal(ev3.Data, &data3))
	assert.Equal(t, float64(1001.0), data3["cdp_timestamp"])
	assert.Equal(t, "loader-1", data3["loader_id"])
}

func TestTabOpened(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()

	_, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	t.Run("page_target_emits_tab_opened", func(t *testing.T) {
		srv.sendToMonitor(t, map[string]any{
			"method": "Target.attachedToTarget",
			"params": map[string]any{
				"sessionId": "sess-tab",
				"targetInfo": map[string]any{
					"targetId": "target-tab", "type": "page",
					"url": "https://example.com", "attached": true,
					"title": "Example",
				},
				"waitingForDebugger": false,
			},
		})
		ev := ec.waitFor(t, "page_tab_opened", 2*time.Second)
		assert.Equal(t, events.Page, ev.Category)
		assert.Equal(t, "Target.attachedToTarget", *ev.Source.Event)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "target-tab", data["target_id"])
		assert.Equal(t, "page", data["target_type"])
		assert.Equal(t, "https://example.com", data["url"])
		assert.Equal(t, "Example", data["title"])
	})

	t.Run("iframe_target_no_tab_opened", func(t *testing.T) {
		cp := ec.checkpoint()
		srv.sendToMonitor(t, map[string]any{
			"method": "Target.attachedToTarget",
			"params": map[string]any{
				"sessionId": "sess-iframe",
				"targetInfo": map[string]any{
					"targetId": "target-iframe", "type": "iframe",
					"url": "https://iframe.example.com", "attached": true,
				},
				"waitingForDebugger": false,
			},
		})
		ec.assertNone(t, "page_tab_opened", cp, 200*time.Millisecond)
	})
}

func TestTargetCrashed(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()

	_, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	srv.sendToMonitor(t, map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId": "sess-crash",
			"targetInfo": map[string]any{
				"targetId": "target-crash", "type": "page",
				"url": "https://crash.example.com", "attached": true,
			},
			"waitingForDebugger": false,
		},
	})
	ec.waitFor(t, "page_tab_opened", 2*time.Second)

	srv.sendToMonitor(t, map[string]any{
		"method":    "Inspector.targetCrashed",
		"sessionId": "sess-crash",
		"params":    map[string]any{},
	})
	ev := ec.waitFor(t, "page_crashed", 2*time.Second)
	assert.Equal(t, events.Page, ev.Category)
	assert.Equal(t, "Inspector.targetCrashed", *ev.Source.Event)
	var data map[string]any
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	assert.Equal(t, "target-crash", data["target_id"])
	assert.Equal(t, "page", data["target_type"])
	assert.Equal(t, "https://crash.example.com", data["url"])
	assert.NotContains(t, data, "status")
	assert.NotContains(t, data, "error_code")
}

func TestTargetCrashedWithReason(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()

	m, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	srv.sendToMonitor(t, map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId": "sess-crash",
			"targetInfo": map[string]any{
				"targetId": "target-crash", "type": "page",
				"url": "https://crash.example.com", "attached": true,
			},
			"waitingForDebugger": false,
		},
	})
	ec.waitFor(t, "page_tab_opened", 2*time.Second)

	// Chrome order: Inspector.targetCrashed followed by Target.targetCrashed.
	cp := ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method":    "Inspector.targetCrashed",
		"sessionId": "sess-crash",
		"params":    map[string]any{},
	})
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetCrashed",
		"params": map[string]any{
			"targetId":  "target-crash",
			"status":    "crashed",
			"errorCode": 11,
		},
	})
	ev := ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	assert.Equal(t, events.Page, ev.Category)
	assert.Equal(t, "Target.targetCrashed", *ev.Source.Event)
	require.NotNil(t, ev.Source.Metadata)
	assert.Equal(t, "sess-crash", (*ev.Source.Metadata)[MetadataKeyCDPSessionID])
	assert.Equal(t, "target-crash", (*ev.Source.Metadata)[MetadataKeyTargetID])
	assert.Equal(t, "page", (*ev.Source.Metadata)[MetadataKeyTargetType])
	var data map[string]any
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	assert.Equal(t, "target-crash", data["target_id"])
	assert.Equal(t, "page", data["target_type"])
	assert.Equal(t, "https://crash.example.com", data["url"])
	assert.Equal(t, "crashed", data["status"])
	assert.Equal(t, float64(11), data["error_code"])

	// Reverse order with errorCode 0 (must serialize 0, not omit, and not duplicate).
	cp = ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetCrashed",
		"params": map[string]any{
			"targetId":  "target-crash",
			"status":    "killed",
			"errorCode": 0,
		},
	})
	srv.sendToMonitor(t, map[string]any{
		"method":    "Inspector.targetCrashed",
		"sessionId": "sess-crash",
		"params":    map[string]any{},
	})
	ev = ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	data = nil
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	assert.Equal(t, "killed", data["status"])
	assert.Equal(t, float64(0), data["error_code"])

	// Confirm neither paired crash emitted a duplicate after the fallback window.
	ec.assertNone(t, EventPageCrashed, ec.checkpoint(), crashReasonWait+50*time.Millisecond)

	// Late Target.targetCrashed arriving after the Inspector fallback flushed must not duplicate.
	cp = ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method":    "Inspector.targetCrashed",
		"sessionId": "sess-crash",
		"params":    map[string]any{},
	})
	ev = ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	assert.Equal(t, "Inspector.targetCrashed", *ev.Source.Event)
	afterFallback := ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetCrashed",
		"params": map[string]any{
			"targetId":  "target-crash",
			"status":    "crashed",
			"errorCode": 11,
		},
	})
	ec.assertNone(t, EventPageCrashed, afterFallback, 50*time.Millisecond)

	// Target.targetDestroyed between Target.targetCrashed and trailing Inspector.targetCrashed must still dedup.
	cp = ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetCrashed",
		"params": map[string]any{
			"targetId":  "target-crash",
			"status":    "killed",
			"errorCode": 9,
		},
	})
	ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	afterReverse := ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetDestroyed",
		"params": map[string]any{"targetId": "target-crash"},
	})
	srv.sendToMonitor(t, map[string]any{
		"method":    "Inspector.targetCrashed",
		"sessionId": "sess-crash",
		"params":    map[string]any{},
	})
	ec.assertNone(t, EventPageCrashed, afterReverse, crashReasonWait+50*time.Millisecond)

	// Target.detachedFromTarget arriving before Inspector.targetCrashed + Target.targetCrashed
	// must recover target identity and emit a single enriched event.
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId": "sess-oopif",
			"targetInfo": map[string]any{
				"targetId": "target-oopif", "type": "iframe",
				"url": "https://frame.example.com", "attached": true,
			},
			"waitingForDebugger": false,
		},
	})
	require.Eventually(t, func() bool {
		m.sessionsMu.RLock()
		_, ok := m.sessions["sess-oopif"]
		m.sessionsMu.RUnlock()
		return ok
	}, time.Second, time.Millisecond)
	cp = ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.detachedFromTarget",
		"params": map[string]any{"sessionId": "sess-oopif", "targetId": "target-oopif"},
	})
	srv.sendToMonitor(t, map[string]any{
		"method":    "Inspector.targetCrashed",
		"sessionId": "sess-oopif",
		"params":    map[string]any{},
	})
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetCrashed",
		"params": map[string]any{
			"targetId":  "target-oopif",
			"status":    "crashed",
			"errorCode": 0,
		},
	})
	ev = ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	data = nil
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	assert.Equal(t, "target-oopif", data["target_id"])
	assert.Equal(t, "iframe", data["target_type"])
	assert.Equal(t, "https://frame.example.com", data["url"])
	assert.Equal(t, "crashed", data["status"])
	assert.Equal(t, float64(0), data["error_code"])
	ec.assertNone(t, EventPageCrashed, ec.checkpoint(), crashReasonWait+50*time.Millisecond)

	// Unattached discovered target crashing via Target.targetCrashed alone.
	cp = ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{
				"targetId": "target-unattached", "type": "page",
				"url": "https://unattached.example.com", "attached": false,
			},
		},
	})
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetCrashed",
		"params": map[string]any{
			"targetId":  "target-unattached",
			"status":    "oom",
			"errorCode": 9,
		},
	})
	ev = ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	data = nil
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	assert.Equal(t, "target-unattached", data["target_id"])
	assert.Equal(t, "page", data["target_type"])
	assert.Equal(t, "https://unattached.example.com", data["url"])
	assert.Equal(t, "oom", data["status"])
	assert.Equal(t, float64(9), data["error_code"])
}

func TestTargetCrashedCanceledOnTelemetryDisable(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()

	m, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	srv.sendToMonitor(t, map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId": "sess-cancel",
			"targetInfo": map[string]any{
				"targetId": "target-cancel", "type": "page",
				"url": "https://cancel.example.com", "attached": true,
			},
			"waitingForDebugger": false,
		},
	})
	ec.waitFor(t, "page_tab_opened", 2*time.Second)

	cp := ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{
		"method":    "Inspector.targetCrashed",
		"sessionId": "sess-cancel",
		"params":    map[string]any{},
	})
	require.Eventually(t, func() bool {
		m.crashMu.Lock()
		_, pending := m.pendingCrashes["target-cancel"]
		m.crashMu.Unlock()
		return pending
	}, time.Second, time.Millisecond)

	require.NoError(t, m.SetTelemetry(false))
	ec.assertNone(t, EventPageCrashed, cp, crashReasonWait+50*time.Millisecond)
}

// A crash on a session the monitor never attached to still emits page_crashed,
// but target_type must stay a valid enum ("other"), not an empty string.
func TestTargetCrashedUntracked(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()

	_, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	srv.sendToMonitor(t, map[string]any{
		"method":    "Inspector.targetCrashed",
		"sessionId": "sess-unknown",
		"params":    map[string]any{},
	})
	ev := ec.waitFor(t, "page_crashed", 2*time.Second)
	assert.Equal(t, events.Page, ev.Category)
	var data map[string]any
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	assert.Equal(t, "other", data["target_type"])
	assert.Equal(t, "", data["target_id"])
	assert.Equal(t, "", data["url"])
}

func TestBindingAndTimeline(t *testing.T) {
	withMonitor := func(t *testing.T) (*testServer, *eventCollector) {
		t.Helper()
		srv := newTestServer(t)
		t.Cleanup(srv.close)
		_, ec, cleanup := startMonitor(t, srv, nil)
		t.Cleanup(cleanup)
		return srv, ec
	}

	t.Run("interaction_click", func(t *testing.T) {
		srv, ec := withMonitor(t)
		srv.sendToMonitor(t, map[string]any{
			"method": "Runtime.bindingCalled",
			"params": map[string]any{
				"name":    "__kernelEvent",
				"payload": `{"type":"interaction_click","x":10,"y":20,"selector":"button","tag":"BUTTON","text":"OK"}`,
			},
		})
		ev := ec.waitFor(t, "interaction_click", 2*time.Second)
		assert.Equal(t, events.Interaction, ev.Category)
		assert.Equal(t, "Runtime.bindingCalled", *ev.Source.Event)
	})

	t.Run("interaction_scroll_settled", func(t *testing.T) {
		srv, ec := withMonitor(t)
		srv.sendToMonitor(t, map[string]any{
			"method": "Runtime.bindingCalled",
			"params": map[string]any{
				"name":    "__kernelEvent",
				"payload": `{"type":"interaction_scroll_settled","from_x":0,"from_y":0,"to_x":0,"to_y":500,"target_selector":"body"}`,
			},
		})
		ev := ec.waitFor(t, "interaction_scroll_settled", 2*time.Second)
		assert.Equal(t, events.Interaction, ev.Category)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, float64(500), data["to_y"])
	})

	t.Run("layout_shift", func(t *testing.T) {
		srv, ec := withMonitor(t)
		srv.sendToMonitor(t, map[string]any{
			"method": "PerformanceTimeline.timelineEventAdded",
			"params": map[string]any{
				"event": map[string]any{
					"type":     "layout-shift",
					"frameId":  "frame-ls",
					"time":     1.5,
					"duration": 0.0,
					"layoutShiftDetails": map[string]any{
						"value":          0.12,
						"hadRecentInput": true,
					},
				},
			},
		})
		ev := ec.waitFor(t, "page_layout_shift", 2*time.Second)
		assert.Equal(t, oapi.Cdp, ev.Source.Kind)
		assert.Equal(t, "PerformanceTimeline.timelineEventAdded", *ev.Source.Event)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "frame-ls", data["source_frame_id"])
		assert.Equal(t, float64(1.5), data["time"])
		shift := data["layout_shift_details"].(map[string]any)
		assert.Equal(t, 0.12, shift["value"])
		assert.Equal(t, true, shift["had_recent_input"])
		_, hasEvent := data["event"]
		assert.False(t, hasEvent, "raw CDP event wrapper must not appear in payload")
	})

	t.Run("unknown_binding_ignored", func(t *testing.T) {
		srv, ec := withMonitor(t)
		srv.sendToMonitor(t, map[string]any{
			"method": "Runtime.bindingCalled",
			"params": map[string]any{
				"name":    "someOtherBinding",
				"payload": `{"type":"interaction_click"}`,
			},
		})
		ec.assertNone(t, "interaction_click", 0, 100*time.Millisecond)
	})

	t.Run("rate_limited_per_session", func(t *testing.T) {
		srv, ec := withMonitor(t)
		// Send two binding events back-to-back within the 50ms window.
		// Only the first should produce a published event.
		before := func() int {
			ec.mu.Lock()
			defer ec.mu.Unlock()
			count := 0
			for _, ev := range ec.events {
				if ev.Type == EventInteractionClick {
					count++
				}
			}
			return count
		}
		countBefore := before()

		for range 3 {
			srv.sendToMonitor(t, map[string]any{
				"method": "Runtime.bindingCalled",
				"params": map[string]any{
					"name":    "__kernelEvent",
					"payload": `{"type":"interaction_click","x":1,"y":1,"selector":"a","tag":"A","text":"x"}`,
				},
			})
		}

		// Wait a bit for async delivery, then check only 1 new event was published.
		time.Sleep(200 * time.Millisecond)
		ec.mu.Lock()
		countAfter := 0
		for _, ev := range ec.events {
			if ev.Type == EventInteractionClick {
				countAfter++
			}
		}
		ec.mu.Unlock()
		assert.Equal(t, countBefore+1, countAfter, "rate limiter should have dropped the 2nd and 3rd events")
	})

	t.Run("keys_use_higher_rate_limit", func(t *testing.T) {
		srv, ec := withMonitor(t)
		// Keystrokes are capped far higher than clicks (bindingKeyMinInterval), so
		// keys spaced above that interval all publish, whereas clicks at the same
		// spacing would be dropped by bindingMinInterval.
		const n = 5
		for i := range n {
			srv.sendToMonitor(t, map[string]any{
				"method": "Runtime.bindingCalled",
				"params": map[string]any{
					"name":    "__kernelEvent",
					"payload": `{"type":"interaction_key","key":"a","selector":"input","tag":"INPUT"}`,
				},
			})
			if i < n-1 {
				time.Sleep(3 * bindingKeyMinInterval)
			}
		}
		require.Eventually(t, func() bool {
			ec.mu.Lock()
			defer ec.mu.Unlock()
			count := 0
			for _, ev := range ec.events {
				if ev.Type == EventInteractionKey {
					count++
				}
			}
			return count == n
		}, 2*time.Second, 20*time.Millisecond, "keystrokes spaced above the key interval must all publish")

		// The payload must survive, not just the event count.
		ec.mu.Lock()
		defer ec.mu.Unlock()
		var data map[string]any
		for _, ev := range ec.events {
			if ev.Type == EventInteractionKey {
				require.NoError(t, json.Unmarshal(ev.Data, &data))
				break
			}
		}
		assert.Equal(t, "a", data["key"])
		assert.Equal(t, "input", data["selector"])
		assert.Equal(t, "INPUT", data["tag"])
	})
}

func TestBindingIntervalFor(t *testing.T) {
	assert.Equal(t, bindingKeyMinInterval, bindingIntervalFor(EventInteractionKey))
	assert.Equal(t, bindingMinInterval, bindingIntervalFor(EventInteractionClick))
	assert.Equal(t, bindingMinInterval, bindingIntervalFor(EventScrollSettled))
	assert.Less(t, bindingKeyMinInterval, bindingMinInterval, "keys must get a higher cap than other events")
}

func TestPerTargetStateMachines(t *testing.T) {
	// attachTarget sends a Target.attachedToTarget message for a page session.
	attachTarget := func(srv *testServer, t *testing.T, sessionID, targetID string) {
		t.Helper()
		srv.sendToMonitor(t, map[string]any{
			"method": "Target.attachedToTarget",
			"params": map[string]any{
				"sessionId": sessionID,
				"targetInfo": map[string]any{
					"targetId": targetID, "type": "page",
					"url": "about:blank", "attached": true,
				},
				"waitingForDebugger": false,
			},
		})
	}

	t.Run("two_tabs_independent", func(t *testing.T) {
		srv := newTestServer(t)
		defer srv.close()
		_, ec, cleanup := startMonitor(t, srv, nil)
		defer cleanup()

		attachTarget(srv, t, "sess-a", "target-a")
		attachTarget(srv, t, "sess-b", "target-b")

		// Navigate sess-a and start a request.
		srv.sendToMonitor(t, map[string]any{
			"method": "Page.frameNavigated", "sessionId": "sess-a",
			"params": map[string]any{"frame": map[string]any{
				"id": "f-a", "url": "https://a.example.com", "loaderId": "l-a",
			}},
		})
		ec.waitFor(t, "page_navigation", 2*time.Second)

		srv.sendToMonitor(t, map[string]any{
			"method": "Network.requestWillBeSent", "sessionId": "sess-a",
			"params": map[string]any{
				"requestId": "req-a", "type": "Document", "loaderId": "l-a",
				"documentURL": "https://a.example.com/",
				"request":     map[string]any{"method": "GET", "url": "https://a.example.com/"},
				"initiator":   map[string]any{"type": "other"},
			},
		})
		ec.waitFor(t, "network_request", 2*time.Second)

		// Navigate sess-b — must not reset sess-a's state machine.
		// With per-session state machines, sess-b starts fresh (netPending=0) and
		// fires its own network_idle after the 500 ms debounce, independently.
		srv.sendToMonitor(t, map[string]any{
			"method": "Page.frameNavigated", "sessionId": "sess-b",
			"params": map[string]any{"frame": map[string]any{
				"id": "f-b", "url": "https://b.example.com", "loaderId": "l-b",
			}},
		})

		// Wait past sess-b's 500 ms debounce so its network_idle fires before we
		// take the checkpoint. The next network_idle will then come from sess-a.
		time.Sleep(700 * time.Millisecond)

		// Checkpoint after sess-b's network_idle has fired so it is excluded, then
		// finish sess-a's request to drive sess-a's own network_idle.
		cp := ec.checkpoint()
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.responseReceived", "sessionId": "sess-a",
			"params": map[string]any{
				"requestId": "req-a", "type": "Document",
				"response": map[string]any{"status": 200, "statusText": "OK", "headers": map[string]any{}, "mimeType": "text/html"},
			},
		})
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.loadingFinished", "sessionId": "sess-a",
			"params": map[string]any{"requestId": "req-a"},
		})

		ev := ec.waitForNew(t, "network_idle", cp, 2*time.Second)
		var data map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &data))
		assert.Equal(t, "sess-a", data["session_id"], "network_idle must be attributed to sess-a")
		assert.Equal(t, "l-a", data["loader_id"])
	})

	t.Run("detach_stops_timer", func(t *testing.T) {
		srv := newTestServer(t)
		defer srv.close()
		_, ec, cleanup := startMonitor(t, srv, nil)
		defer cleanup()

		attachTarget(srv, t, "sess-c", "target-c")

		srv.sendToMonitor(t, map[string]any{
			"method": "Page.frameNavigated", "sessionId": "sess-c",
			"params": map[string]any{"frame": map[string]any{
				"id": "f-c", "url": "https://c.example.com", "loaderId": "l-c",
			}},
		})
		ec.waitFor(t, "page_navigation", 2*time.Second)

		// Start a request, then finish it (arms the 500 ms network_idle timer).
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.requestWillBeSent", "sessionId": "sess-c",
			"params": map[string]any{
				"requestId": "req-c", "type": "Document", "loaderId": "l-c",
				"documentURL": "https://c.example.com/",
				"request":     map[string]any{"method": "GET", "url": "https://c.example.com/"},
				"initiator":   map[string]any{"type": "other"},
			},
		})
		ec.waitFor(t, "network_request", 2*time.Second)
		srv.sendToMonitor(t, map[string]any{
			"method": "Network.loadingFinished", "sessionId": "sess-c",
			"params": map[string]any{"requestId": "req-c"},
		})

		// Detach before the 500 ms timer fires; readLoop processes messages in
		// order so the stop() call lands well within the debounce window.
		srv.sendToMonitor(t, map[string]any{
			"method": "Target.detachedFromTarget",
			"params": map[string]any{"sessionId": "sess-c"},
		})

		ec.assertNone(t, "network_idle", 0, 1200*time.Millisecond)
	})
}

func BenchmarkProxyErrorCode(b *testing.B) {
	normal := json.RawMessage(`{"Content-Type":"text/html","Cache-Control":"no-cache","Server":"nginx","X-Powered-By":"Express","Accept-Ranges":"bytes","Content-Length":"1253"}`)
	originErr := json.RawMessage(`{"Content-Type":"text/html","Cache-Control":"no-cache","Server":"nginx","X-Powered-By":"Express"}`)
	branded := json.RawMessage(`{"Content-Type":"text/html","Cache-Control":"no-store","X-Kernel-Proxy-Error":"provider_blacklisted","X-Kernel-Session-Id":"sess-123"}`)

	b.Run("normal_no_header", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			proxyErrorCode(normal)
		}
	})
	b.Run("origin_5xx_no_header", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			proxyErrorCode(originErr)
		}
	})
	b.Run("branded", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			proxyErrorCode(branded)
		}
	})
}
