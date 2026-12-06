package handlers

import (
	"testing"

	"github.com/grishalr/courier-social/internal/oauth"
)

func TestVerifySubject(t *testing.T) {
	state := &oauth.OAuthState{DID: "did:plc:alice"}
	if err := verifySubject(&oauth.TokenResponse{Sub: "did:plc:alice"}, state); err != nil {
		t.Fatalf("matching sub rejected: %v", err)
	}
	// An authorization server naming another account must not get a session for it.
	if err := verifySubject(&oauth.TokenResponse{Sub: "did:plc:victim"}, state); err == nil {
		t.Fatal("mismatched sub accepted")
	}
	if err := verifySubject(&oauth.TokenResponse{}, state); err == nil {
		t.Fatal("empty sub accepted")
	}
	if err := verifySubject(&oauth.TokenResponse{Sub: "did:plc:alice"}, &oauth.OAuthState{}); err == nil {
		t.Fatal("state without DID accepted")
	}
}
