package provider

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpenCodeRequestRejectsOversizedJSONBody(t *testing.T) {
	// A body one byte past the cap must fail cleanly, not decode partially.
	filler := bytes.Repeat([]byte("a"), maxOpenCodeResponseBytes+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":"`))
		_, _ = w.Write(filler)
		_, _ = w.Write([]byte(`"}`))
	}))
	defer srv.Close()

	prov := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL})
	var out struct {
		Data string `json:"data"`
	}
	err := prov.request(context.Background(), http.MethodGet, "/api/huge", nil, &out)
	if !errors.Is(err, errOpenCodeResponseTooLarge) {
		t.Fatalf("request error = %v, want errOpenCodeResponseTooLarge", err)
	}
	if out.Data != "" {
		t.Fatalf("oversized body was decoded into the output (%d bytes)", len(out.Data))
	}
}

func TestOpenCodeRequestDecodesBodyWithinCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":"` + strings.Repeat("b", 1024) + `"}` + "\n"))
	}))
	defer srv.Close()

	prov := NewOpenCode(OpenCodeConfig{BaseURL: srv.URL})
	var out struct {
		Data string `json:"data"`
	}
	if err := prov.request(context.Background(), http.MethodGet, "/api/small", nil, &out); err != nil {
		t.Fatalf("request: %v", err)
	}
	if len(out.Data) != 1024 {
		t.Fatalf("decoded data length = %d, want 1024", len(out.Data))
	}
}
