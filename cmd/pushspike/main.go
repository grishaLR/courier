// Command pushspike registers a Web Push subscription with an ATProto app that
// delivers notifications by Web Push (Colibri first), then receives, decrypts
// and prints each push. It is a development tool for learning an app's push
// payload before building a relay for it; it does not touch production.
//
// Run a tunnel to the receiver first (Colibri's server must reach it):
//
//	ngrok http 8787
//
// then `go run ./cmd/pushspike`. It finds the ngrok URL itself and asks for
// the handle and an app password (input hidden). Flags and the
// PUSHSPIKE_APP_PASSWORD variable skip the prompts.
//
// Ctrl-C unregisters the subscription before exiting.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/grishalr/courier-social/internal/push"
)

func main() {
	handle := flag.String("handle", "", "handle or DID of the test account")
	publicURL := flag.String("public-url", "", "public https URL that reaches -addr (e.g. an ngrok URL)")
	addr := flag.String("addr", "127.0.0.1:8787", "local listen address")
	service := flag.String("service", "did:web:api.colibri.social#colibri_notifs", "atproto-proxy target for push registration")
	nsid := flag.String("nsid", "social.colibri.beta.notification", "NSID prefix of the app's registerPush/unregisterPush")
	platform := flag.String("platform", "web", "platform value sent with registerPush")
	outPath := flag.String("out", "pushspike.jsonl", "file to append decrypted pushes to")
	flag.Parse()

	if *publicURL == "" {
		u, err := ngrokURL()
		if err != nil {
			log.Fatalf("no -public-url and couldn't find a running ngrok tunnel (start `ngrok http 8787` first): %v", err)
		}
		*publicURL = u
		log.Printf("using ngrok tunnel %s", u)
	}
	in := bufio.NewReader(os.Stdin)
	if *handle == "" {
		fmt.Print("Handle of the account that should receive notifications: ")
		line, _ := in.ReadString('\n')
		*handle = strings.TrimSpace(line)
	}
	password := os.Getenv("PUSHSPIKE_APP_PASSWORD")
	if password == "" {
		password = readHidden(in, "App password for "+*handle+" (hidden): ")
	}
	if *handle == "" || password == "" {
		log.Fatal("need a handle and an app password")
	}
	if !strings.HasPrefix(*publicURL, "https://") {
		log.Fatal("-public-url must be https")
	}

	did, pds, err := resolve(*handle)
	if err != nil {
		log.Fatalf("resolve %s: %v", *handle, err)
	}
	log.Printf("account %s on %s", did, pds)

	token, err := createSession(pds, did, password)
	if err != nil {
		log.Fatalf("createSession: %v", err)
	}

	recv, err := push.NewWebPushReceiver()
	if err != nil {
		log.Fatal(err)
	}
	secretPath := make([]byte, 16)
	rand.Read(secretPath)
	path := "/push/" + hex.EncodeToString(secretPath)
	endpoint := strings.TrimRight(*publicURL, "/") + path

	out, err := os.OpenFile(*outPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatal(err)
	}
	defer out.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 16384))
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		fmt.Println("\n──────── push received", time.Now().Format(time.TimeOnly), "────────")
		for _, h := range []string{"Content-Encoding", "TTL", "Urgency", "Topic"} {
			if v := r.Header.Get(h); v != "" {
				fmt.Printf("%s: %s\n", h, v)
			}
		}
		if claims := vapidClaims(r.Header.Get("Authorization")); claims != "" {
			fmt.Println("VAPID:", claims)
		}
		plain, err := recv.Decrypt(body)
		if err != nil {
			fmt.Printf("decrypt failed (%d bytes): %v\n", len(body), err)
			w.WriteHeader(http.StatusCreated) // don't make the sender drop us
			return
		}
		var pretty bytes.Buffer
		if json.Indent(&pretty, plain, "", "  ") == nil {
			fmt.Println(pretty.String())
		} else {
			fmt.Printf("%q\n", plain)
		}
		rec, _ := json.Marshal(map[string]any{"at": time.Now().UTC(), "payload": json.RawMessage(validJSON(plain))})
		out.Write(append(rec, '\n'))
		w.WriteHeader(http.StatusCreated)
	})
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	reg := map[string]string{
		"provider": "webpush",
		"platform": *platform,
		"endpoint": endpoint,
		"p256dh":   recv.P256dh(),
		"auth":     recv.Auth(),
	}
	if err := xrpcProcedure(pds, token, *service, *nsid+".registerPush", reg); err != nil {
		log.Fatalf("registerPush: %v", err)
	}
	log.Printf("registered with %s — waiting for pushes (Ctrl-C to unregister and quit)", *service)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	if err := xrpcProcedure(pds, token, *service, *nsid+".unregisterPush",
		map[string]string{"provider": "webpush", "endpoint": endpoint}); err != nil {
		log.Printf("unregisterPush: %v", err)
	} else {
		log.Printf("unregistered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
}

var httpClient = &http.Client{Timeout: 20 * time.Second}

func resolve(handle string) (did, pds string, err error) {
	did = strings.TrimPrefix(handle, "@")
	if !strings.HasPrefix(did, "did:") {
		var res struct{ Did string }
		if err := getJSON("https://public.api.bsky.app/xrpc/com.atproto.identity.resolveHandle?handle="+url.QueryEscape(did), &res); err != nil {
			return "", "", err
		}
		did = res.Did
	}
	var docURL string
	switch {
	case strings.HasPrefix(did, "did:plc:"):
		docURL = "https://plc.directory/" + did
	case strings.HasPrefix(did, "did:web:"):
		docURL = "https://" + strings.TrimPrefix(did, "did:web:") + "/.well-known/did.json"
	default:
		return "", "", fmt.Errorf("unsupported DID %q", did)
	}
	var doc struct {
		Service []struct {
			ID              string `json:"id"`
			ServiceEndpoint string `json:"serviceEndpoint"`
		} `json:"service"`
	}
	if err := getJSON(docURL, &doc); err != nil {
		return "", "", err
	}
	for _, s := range doc.Service {
		if s.ID == "#atproto_pds" || strings.HasSuffix(s.ID, "#atproto_pds") {
			return did, strings.TrimRight(s.ServiceEndpoint, "/"), nil
		}
	}
	return "", "", fmt.Errorf("no PDS in DID document")
}

func createSession(pds, identifier, password string) (string, error) {
	b, _ := json.Marshal(map[string]string{"identifier": identifier, "password": password})
	resp, err := httpClient.Post(pds+"/xrpc/com.atproto.server.createSession", "application/json", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%d: %s", resp.StatusCode, body)
	}
	var s struct{ AccessJwt string }
	if err := json.Unmarshal(body, &s); err != nil || s.AccessJwt == "" {
		return "", fmt.Errorf("no access token in response")
	}
	return s.AccessJwt, nil
}

func xrpcProcedure(pds, token, proxy, nsid string, input any) error {
	b, _ := json.Marshal(input)
	req, _ := http.NewRequest(http.MethodPost, pds+"/xrpc/"+nsid, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("atproto-proxy", proxy)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%d: %s", resp.StatusCode, body)
	}
	return nil
}

func getJSON(u string, v any) error {
	resp, err := httpClient.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %d", u, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

// vapidClaims shows who signed the push: the JWT's claims and the sender's key.
// ngrokURL asks a local ngrok agent for its public https URL.
func ngrokURL() (string, error) {
	var res struct {
		Tunnels []struct {
			PublicURL string `json:"public_url"`
		} `json:"tunnels"`
	}
	if err := getJSON("http://127.0.0.1:4040/api/tunnels", &res); err != nil {
		return "", err
	}
	for _, t := range res.Tunnels {
		if strings.HasPrefix(t.PublicURL, "https://") {
			return t.PublicURL, nil
		}
	}
	return "", fmt.Errorf("ngrok has no https tunnel")
}

// readHidden reads a line without echoing it (falls back to visible input if
// stty is unavailable).
func readHidden(in *bufio.Reader, prompt string) string {
	fmt.Print(prompt)
	off := exec.Command("stty", "-echo")
	off.Stdin = os.Stdin
	hidden := off.Run() == nil
	line, _ := in.ReadString('\n')
	if hidden {
		on := exec.Command("stty", "echo")
		on.Stdin = os.Stdin
		on.Run()
		fmt.Println()
	}
	return strings.TrimSpace(line)
}

func vapidClaims(authz string) string {
	if !strings.HasPrefix(authz, "vapid ") {
		return ""
	}
	var t, k string
	for _, part := range strings.Split(strings.TrimPrefix(authz, "vapid "), ",") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "t="); ok {
			t = v
		} else if v, ok := strings.CutPrefix(part, "k="); ok {
			k = v
		}
	}
	segs := strings.Split(t, ".")
	if len(segs) != 3 {
		return "k=" + k
	}
	claims, _ := base64.RawURLEncoding.DecodeString(segs[1])
	return string(claims) + " k=" + k
}

func validJSON(b []byte) []byte {
	if json.Valid(b) {
		return b
	}
	q, _ := json.Marshal(string(b))
	return q
}
