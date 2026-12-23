{
  lib,
  buildGoModule,
  go_1_27,
  version,
  program ? "cadastre",
}:
let
  sourceAddress = "registry.opentofu.org/north-lab/cadastre";
  # OpenTofu passes over a version of a commit, because it takes it for a pre-release. The
  # time of the commit makes one that it accepts, and that grows.
  pluginVersion = "0.0.${lib.elemAt (lib.splitString "-" version) 1}";
  isProvider = program == "terraform-provider-cadastre";
in
(buildGoModule.override { go = go_1_27; }) {
  pname = program;
  inherit version;

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
    ];
  };

  # After a change to go.mod, `nix build` fails and prints the new one.
  vendorHash = "sha256-2IqI7c91roX4IobW6EfgUM+SRZxgYn098VD7qY2GMjM=";
  # Both programs then share one download.
  overrideModAttrs = _: { name = "cadastre-go-modules"; };

  subPackages = [ "cmd/${program}" ];
  env.CGO_ENABLED = 0;
  ldflags = [
    "-s"
    "-w"
    "-X github.com/North-Lab/cadastre/internal/version.stamped=${version}"
  ];

  # The go-test check runs the tests, which need a network and several programs.
  doCheck = false;

  # OpenTofu's withPlugins looks there, and does not follow links.
  postInstall = lib.optionalString isProvider ''
    dir=$out/libexec/terraform-providers/${sourceAddress}/${pluginVersion}/$(go env GOOS)_$(go env GOARCH)
    mkdir -p "$dir"
    mv $out/bin/${program} "$dir/"
    ln -s "$dir/${program}" $out/bin/${program}
  '';
  passthru = lib.optionalAttrs isProvider { provider-source-address = sourceAddress; };

  doInstallCheck = true;
  installCheckPhase = ''
    runHook preInstallCheck
    test "$($out/bin/${program} version)" = "${program} ${version}"
    runHook postInstallCheck
  '';

  meta = {
    description =
      if isProvider then "OpenTofu provider for Cadastre" else "DNS, DHCP and IPAM as one system";
    homepage = "https://github.com/North-Lab/cadastre";
    mainProgram = program;
    platforms = lib.platforms.linux;
  };
}
