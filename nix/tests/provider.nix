# OpenTofu finds the provider without a registry.
{ pkgs, terraform-provider-cadastre }:
pkgs.runCommand "cadastre-provider-test"
  { nativeBuildInputs = [ (pkgs.opentofu.withPlugins (_: [ terraform-provider-cadastre ])) ]; }
  ''
    cat >main.tf <<EOF
    terraform {
      required_providers {
        cadastre = { source = "north-lab/cadastre" }
      }
    }
    resource "cadastre_zone" "home" { name = "home.example" }
    EOF
    export HOME=$PWD
    tofu init
    tofu validate
    touch $out
  ''
