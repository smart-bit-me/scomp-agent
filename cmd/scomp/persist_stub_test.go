//go:build fakeshellonly

package main

import "testing"

func TestPersistUnavailableInFakeshellBuild(t *testing.T) {
	if err := persistAgent("wss://example.test/agent", "fakeshell", "review-host"); err == nil {
		t.Fatal("persist is available in the fakeshellonly build")
	}
}
