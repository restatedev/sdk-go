// This example shows how to encrypt the values stored by Restate.
//
// Start the service and register it as usual:
//
//	export ENCRYPTION_KEY=$(openssl rand -base64 32)
//	go run .
//	restate deployments register http://localhost:9080
//
// Then invoke it with a client using the same key:
//
//	go run . call Francesco
package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"os"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"github.com/restatedev/sdk-go/server"
)

type Greeter struct{}

func (Greeter) Greet(ctx restate.Context, name string) (string, error) {
	// The input, the result of Run and the output are all encrypted before being sent to Restate
	return restate.Run(ctx, func(ctx restate.RunContext) (string, error) {
		return "You said hi to " + name + "!", nil
	})
}

func main() {
	key, err := base64.StdEncoding.DecodeString(os.Getenv("ENCRYPTION_KEY"))
	if err != nil {
		log.Fatalf("ENCRYPTION_KEY is not valid base64: %v", err)
	}
	codec, err := newAESGCMCodec(key)
	if err != nil {
		log.Fatalf("Invalid ENCRYPTION_KEY: %v", err)
	}

	if len(os.Args) == 3 && os.Args[1] == "call" {
		client := ingress.NewClient("http://localhost:8080", ingress.WithJournalValueCodec(codec))
		greeting, err := ingress.Service[string, string](client, "Greeter", "Greet").Request(context.Background(), os.Args[2])
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(greeting)
		return
	}

	srv := server.NewRestate().
		Bind(restate.Reflect(Greeter{})).
		WithJournalValueCodec(codec)
	if err := srv.Start(context.Background(), ":9080"); err != nil {
		log.Fatal(err)
	}
}
