// Command serve runs only the S3 server, for tests that need nothing else. It prints "ready" once
// it listens. It checks the signatures of the key pair in AWS_ACCESS_KEY_ID and
// AWS_SECRET_ACCESS_KEY, or of the pair gobag and gobag.
package main

import (
	"cmp"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"

	"github.com/rehearsal-labs/gobag/internal/s3"
)

func main() {
	log.SetFlags(0)
	address := flag.String("address", "127.0.0.1:9000", "the address to listen on")
	folder := flag.String("folder", "", "an existing folder for large bodies")
	flag.Parse()
	if *folder == "" {
		log.Fatal("Pass -folder with the path of an existing folder.")
	}
	listener, err := net.Listen("tcp", *address)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("ready")
	log.Fatal(http.Serve(listener, s3.New(*folder, s3.Credentials{
		AccessKeyID:     cmp.Or(os.Getenv("AWS_ACCESS_KEY_ID"), "gobag"),
		SecretAccessKey: cmp.Or(os.Getenv("AWS_SECRET_ACCESS_KEY"), "gobag"),
	})))
}
