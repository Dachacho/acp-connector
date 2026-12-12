package main

import "testing"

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
