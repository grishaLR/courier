package main

import (
	"testing"

	"github.com/grishalr/courier-social/internal/classifier"
)

// Notifications relayed from pushing apps carry a display name but no handle.
func TestFormatPushInboundMention(t *testing.T) {
	title, body := formatPush(&EnrichedNotification{
		Type:        classifier.Mention,
		Collection:  "social.colibri",
		FromName:    "resident atlien he/him",
		AppName:     "Colibri",
		SubjectText: "@grisha's evil twin yo yo",
		URI:         "social.colibri:did:plc:xvzzrfy23bkutm5ie5gelvr4/3n3xw3ibwjs4r",
	})
	if title != "Mentioned from Colibri" {
		t.Errorf("title = %q", title)
	}
	if body != "resident atlien he/him mentioned you\n@grisha's evil twin yo yo" {
		t.Errorf("body = %q", body)
	}
}
