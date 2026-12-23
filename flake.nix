{
  description = "Cadastre: DNS, DHCP and IPAM as one system";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs =
    { self, nixpkgs }:
    let
      inherit (nixpkgs) lib;
      forEachSystem =
        f: lib.genAttrs [ "x86_64-linux" "aarch64-linux" ] (system: f nixpkgs.legacyPackages.${system});

      # What Go would call this commit. A flake knows neither tags nor, when it has
      # uncommitted changes, a commit.
      version = "v0.0.0-${self.lastModifiedDate}-${
        if self ? rev then lib.substring 0 12 self.rev else "000000000000+dirty"
      }";
      # OpenTofu passes over a version of a commit, because it takes it for a pre-release.
      # The time of the commit makes one that it accepts, and that grows.
      pluginVersion = "0.0.${self.lastModifiedDate}";
    in
    {
      packages = forEachSystem (pkgs: rec {
        cadastre = pkgs.callPackage ./nix/package.nix { inherit version pluginVersion; };
        terraform-provider-cadastre = pkgs.callPackage ./nix/package.nix {
          inherit version pluginVersion;
          program = "terraform-provider-cadastre";
        };
        default = cadastre;
      });

      nixosModules = rec {
        cadastre = import ./nix/module.nix self;
        default = cadastre;
      };

      checks = forEachSystem (
        pkgs:
        let
          module = self.nixosModules.cadastre;
          packages = self.packages.${pkgs.stdenv.hostPlatform.system};
        in
        {
          inherit (packages) cadastre terraform-provider-cadastre;
          cluster = import ./nix/tests/cluster.nix {
            inherit pkgs module;
            inherit (packages) cadastre;
          };
          provider = import ./nix/tests/provider.nix {
            inherit pkgs;
            inherit (packages) terraform-provider-cadastre;
          };
          module = import ./nix/tests/module.nix { inherit pkgs module nixpkgs; };
        }
      );

      formatter = forEachSystem (pkgs: pkgs.nixfmt);
    };
}
