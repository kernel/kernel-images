package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPHealthOKAcceptsAny200Response(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	if !httpHealthOK(server.URL) {
		t.Fatal("health probe rejected a 200 response")
	}
	if httpProbeOK(server.URL) {
		t.Fatal("CDP probe accepted a response without a Browser field")
	}
}

func TestHTTPProbeOKRequiresBrowserField(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Browser":"Chrome/155.0"}`))
	}))
	defer server.Close()

	if !httpProbeOK(server.URL) {
		t.Fatal("CDP probe rejected a version response")
	}
}
