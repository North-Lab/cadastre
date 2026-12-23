// Command terraform-provider-cadastre is the OpenTofu provider. OpenTofu
// finds a provider by this file name and starts it itself.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/North-Lab/cadastre/internal/provider"
	"github.com/North-Lab/cadastre/internal/version"
)

func main() {
	if printVersion(os.Args[1:], os.Stdout) {
		return
	}
	err := providerserver.Serve(context.Background(), provider.New, providerserver.ServeOpts{
		Address: "registry.opentofu.org/north-lab/cadastre",
	})
	if err != nil {
		log.Fatal(err)
	}
}

func printVersion(args []string, stdout io.Writer) bool {
	if !slices.Equal(args, []string{"version"}) {
		return false
	}
	fmt.Fprintln(stdout, "terraform-provider-cadastre", version.String())
	return true
}
