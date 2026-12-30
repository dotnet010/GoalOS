package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// TestComputeHMAC_StandardVector — layer: unit, lane: routine。
func TestComputeHMAC_StandardVector(t *testing.T) {
	token := "unit-test-token"
	payload := []byte(`{"type":"result","action_id":"a1","status":"success"}`)
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write(payload)
	want := hex.EncodeToString(mac.Sum(nil))
	if got := computeHMAC(payload, token); got != want {
		t.Fatalf("computeHMAC mismatch: got %s want %s", got, want)
	}
}
