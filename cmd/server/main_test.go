package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMCPBaseURL(t *testing.T) {
	tests := []struct {
		addr string
		want string
	}{
		{addr: "127.0.0.1:7337", want: "http://127.0.0.1:7337"},
		{addr: ":7337", want: "http://127.0.0.1:7337"},
		{addr: "0.0.0.0:7337", want: "http://127.0.0.1:7337"},
		{addr: "[::]:7337", want: "http://127.0.0.1:7337"},
		{addr: "[::1]:7337", want: "http://[::1]:7337"},
		{addr: "localhost:7337", want: "http://localhost:7337"},
		{addr: "bad", want: "http://bad"},
	}
	for _, tc := range tests {
		if got := mcpBaseURL(tc.addr); got != tc.want {
			t.Errorf("mcpBaseURL(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

func TestDatabaseLock(t *testing.T) {
	path := t.TempDir() + "/state.db"
	first, err := lockDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockDatabase(path); err == nil {
		second.Close()
		first.Close()
		t.Fatal("second daemon acquired lock")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := lockDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}

func TestProbeOpenCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pass, _ := r.BasicAuth(); pass != "right" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close()

	cases := []struct {
		name, url, password string
		want                openCodeProbe
	}{
		{"accepted", srv.URL, "right", openCodeUp},
		{"rejected", srv.URL, "wrong", openCodeUnauthorized},
		{"down", downURL, "right", openCodeDown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := probeOpenCode(context.Background(), tc.url, tc.password); got != tc.want {
				t.Fatalf("probeOpenCode = %v, want %v", got, tc.want)
			}
		})
	}
}
