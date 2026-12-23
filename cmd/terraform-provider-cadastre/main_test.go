package main

import (
	"bytes"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"

	cadastre "github.com/North-Lab/cadastre/internal/provider"
	"github.com/North-Lab/cadastre/internal/version"
)

func TestVersionIsPrintedAndToldToOpenTofu(t *testing.T) {
	var stdout bytes.Buffer
	if !printVersion([]string{"version"}, &stdout) || stdout.String() != "terraform-provider-cadastre "+version.String()+"\n" {
		t.Errorf("version printed %q", stdout.String())
	}
	if printVersion(nil, &stdout) {
		t.Error("without an argument, as OpenTofu starts it, the provider only printed its version")
	}
	var metadata provider.MetadataResponse
	cadastre.New().Metadata(t.Context(), provider.MetadataRequest{}, &metadata)
	if metadata.Version != version.String() {
		t.Errorf("OpenTofu is told the version %q", metadata.Version)
	}
}
