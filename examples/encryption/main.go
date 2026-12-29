// This example encrypts the values stored by Restate with the AWS KMS codec in codec.go, set on both the server
// and the ingress client.
//
// KMS_KEY_ID is the ID, ARN or alias of a symmetric KMS key. The region and credentials come from the default AWS
// configuration. Both the service and the client need kms:GenerateDataKey and kms:Decrypt on the key: the codec
// creates a DEK at startup, even to only read.
//
// Start the service and register it as usual:
//
//	export AWS_REGION=my-region KMS_KEY_ID=alias/my-key
//	go run .
//	restate deployments register http://localhost:9080
//
// Then invoke it from another terminal, with the same variables set:
//
//	go run . save alice 'my secret'
//	go run . read alice
//
// The stored note is encrypted. This prints it in base64, starting with UlR2MQ ("RTv1"):
//
//	restate kv get --binary SecretNotes alice
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"github.com/restatedev/sdk-go/server"
)

// SecretNotes is a virtual object whose inputs, outputs, state and Run results are all encrypted. Its keys (such as
// "alice"), names, headers and failure messages are not.
type SecretNotes struct{}

func (SecretNotes) Save(ctx restate.ObjectContext, note string) (string, error) {
	restate.Set(ctx, "note", note)
	return restate.Run(ctx, func(ctx restate.RunContext) (string, error) {
		return fmt.Sprintf("saved %d bytes", len(note)), nil
	}, restate.WithName("audit"))
}

func (SecretNotes) Read(ctx restate.ObjectSharedContext) (*string, error) {
	return restate.Get[*string](ctx, "note")
}

func main() {
	ctx := context.Background()

	keyID := os.Getenv("KMS_KEY_ID")
	if keyID == "" {
		log.Fatal("Set KMS_KEY_ID to the ID, ARN or alias of the KMS key that wraps the DEKs")
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatal(err)
	}
	codec, err := newKMSCodec(ctx, kms.NewFromConfig(cfg), keyID)
	if err != nil {
		log.Fatal(err)
	}

	if len(os.Args) == 1 {
		srv := server.NewRestate().
			Bind(restate.Reflect(SecretNotes{})).
			WithJournalValueCodec(codec)
		if err := srv.Start(ctx, ":9080"); err != nil {
			log.Fatal(err)
		}
		return
	}

	// Request bodies and responses are encrypted too, so the client needs the same codec
	client := ingress.NewClient("http://localhost:8080", ingress.WithJournalValueCodec(codec))
	switch args := os.Args[1:]; {
	case len(args) == 3 && args[0] == "save":
		res, err := ingress.Object[string, string](client, "SecretNotes", args[1], "Save").Request(ctx, args[2])
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(res)
	case len(args) == 2 && args[0] == "read":
		note, err := ingress.Object[restate.Void, *string](client, "SecretNotes", args[1], "Read").Request(ctx, restate.Void{})
		if err != nil {
			log.Fatal(err)
		}
		if note == nil {
			fmt.Println("no note")
			return
		}
		fmt.Println(*note)
	default:
		log.Fatal("Usage: go run . [save KEY NOTE | read KEY]")
	}
}
