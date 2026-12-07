// Command sign prints a signed URL for the edge cache demo.
//
//	go run ./cmd/sign --url 'http://localhost:8080/asset' --secret "$EDGE_SIGNING_SECRET"
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/alexferl/zerohttp/middleware/signedurl"
)

func main() {
	rawURL := flag.String("url", "", "URL to sign (required)")
	secret := flag.String("secret", os.Getenv("EDGE_SIGNING_SECRET"), "HMAC secret (default: EDGE_SIGNING_SECRET)")
	ttl := flag.Duration("ttl", 5*time.Minute, "signature lifetime")
	flag.Parse()

	if *rawURL == "" || *secret == "" {
		flag.Usage()
		log.Fatal("--url and --secret (or EDGE_SIGNING_SECRET) are required")
	}
	if len(*secret) < 32 {
		log.Fatal("--secret must be at least 32 bytes")
	}

	signer := signedurl.NewSigner(signedurl.Config{Secret: []byte(*secret)})
	signed, err := signer.Sign(*rawURL, http.MethodGet, time.Now().Add(*ttl))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(signed)
}
