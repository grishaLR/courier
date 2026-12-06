// Command vapidkeys prints a new VAPID key pair for UnifiedPush / Web Push.
//
//	go run ./cmd/vapidkeys
//	fly secrets set VAPID_PUBLIC_KEY=... VAPID_PRIVATE_KEY=...
//
// Keep the pair stable: changing it makes every existing UnifiedPush
// registration fail until the app re-registers with the new public key.
package main

import (
	"fmt"
	"log"

	webpush "github.com/SherClockHolmes/webpush-go"
)

func main() {
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("VAPID_PUBLIC_KEY=%s\nVAPID_PRIVATE_KEY=%s\n", pub, priv)
}
