package main

import "testing"

func TestLoopback(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:7432", "http://[::1]:7432/"} {
		if _, err := loopback(address); err != nil {
			t.Error(address, err)
		}
	}
	for _, address := range []string{"http://example.com", "http://localhost:7432", "https://127.0.0.1", "http://10.0.0.1:80", "http://user@127.0.0.1", "http://127.0.0.1/path", "127.0.0.1:7432"} {
		if _, err := loopback(address); err == nil {
			t.Error("accepted", address)
		}
	}
}
