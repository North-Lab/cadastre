// Command terraform-provider-cadastre is the OpenTofu provider. OpenTofu
// finds a provider by this file name and starts it itself.
package main

import (
	"context"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/North-Lab/cadastre/internal/provider"
)

func main() {
	err := providerserver.Serve(context.Background(), provider.New, providerserver.ServeOpts{
		Address: "registry.opentofu.org/north-lab/cadastre",
	})
	if err != nil {
		log.Fatal(err)
	}
}
