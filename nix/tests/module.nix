# What the module makes of its options, for the cases that need no running machine.
{
  pkgs,
  module,
  nixpkgs,
}:
let
  inherit (pkgs) lib;

  required = {
    api.listen = [ "192.0.2.1:8443" ];
    dns.listen = [
      "192.0.2.1:53"
      "[2001:db8::1]:53"
    ];
    encryption_key_file = "/run/secrets/encryption-key";
    api.certificate_file = "/run/secrets/tls.crt";
    api.private_key_file = "/run/secrets/tls.key";
    emergency_admin.password_hash_file = "/run/secrets/admin-hash";
  };

  system =
    settings: others:
    nixpkgs.lib.nixosSystem {
      modules = [
        module
        {
          nixpkgs.pkgs = pkgs;
          system.stateVersion = lib.trivial.release;
          networking.hostName = "dns-1";
          services.cadastre = {
            enable = true;
            settings = lib.recursiveUpdate required settings;
          };
        }
        others
      ];
    };
  machine = settings: others: (system settings others).config;

  settingNames =
    let
      inherit ((system { } { }).options.services.cadastre) settings;
      options = removeAttrs (settings.type.getSubOptions [ ]) [ "_module" ];
    in
    map (option: lib.concatStringsSep "." option.loc) (lib.collect lib.isOption options);

  serviceOf = config: config.systemd.services.cadastre.serviceConfig;
  bootstrapOf = config: lib.importTOML config.environment.etc."cadastre/bootstrap.toml".source;
  refuses =
    settings:
    !(builtins.tryEval (builtins.deepSeq (machine settings { }).services.cadastre.settings true))
    .success;

  plain = machine { } { };
  full = {
    metrics.listen = [ "192.0.2.1:9153" ];
    cluster.address = "192.0.2.1:8444";
    virtual_ip.interface = "eth1";
    snapshots.directory = "/var/backups/cadastre";
  };
  open = {
    services.cadastre.openFirewall = true;
  };
  opened = machine full open;
  openedNftables = machine full (open // { networking.nftables.enable = true; });
  everythingOpen = machine full {
    services.cadastre = {
      openFirewall = true;
      openFirewallForApi = true;
      openFirewallForMetrics = true;
    };
  };

  expectations = {
    # A Go test compares the same list with what the node reads.
    "the settings are those of the bootstrap file, in nix/tests/settings.json" =
      lib.naturalSort settingNames == lib.naturalSort (lib.importJSON ./settings.json);
    "a node that was removed, has the wrong version or waits to join is not started again" =
      lib.all
        (
          config:
          (serviceOf config).RestartPreventExitStatus == [
            3
            4
            5
          ]
        )
        [
          plain
          (machine { } { services.cadastre.createCluster = false; })
        ];
    "a removal shows as a failure" = (serviceOf plain).SuccessExitStatus == 3;

    "only the settings that are set are in the bootstrap file" =
      bootstrapOf plain == required
      // {
        data_dir = "/var/lib/cadastre";
        node.id = "dns-1";
      };
    "every setting reaches the bootstrap file" =
      bootstrapOf opened == lib.recursiveUpdate (bootstrapOf plain) full;

    "a node without a virtual IP can only use low ports" =
      (serviceOf plain).AmbientCapabilities == [ "CAP_NET_BIND_SERVICE" ]
      && (serviceOf plain).CapabilityBoundingSet == [ "CAP_NET_BIND_SERVICE" ]
      && !(lib.elem "AF_PACKET" (serviceOf plain).RestrictAddressFamilies);
    "a node with high ports has no privileges" =
      let
        lines =
          lib.splitString "\n"
            (machine {
              dns.listen = [ "192.0.2.1:5353" ];
            } { }).systemd.units."cadastre.service".text;
      in
      lib.elem "CapabilityBoundingSet=" lines && !(lib.any (lib.hasInfix "CAP_") lines);
    "a virtual IP brings its privileges" =
      (serviceOf opened).CapabilityBoundingSet == [
        "CAP_NET_BIND_SERVICE"
        "CAP_NET_ADMIN"
        "CAP_NET_RAW"
      ];

    "the firewall stays closed at first" =
      plain.networking.firewall.allowedTCPPorts == [ ]
      && plain.networking.firewall.allowedUDPPorts == [ ];
    "the API and metrics stay closed" =
      opened.networking.firewall.allowedTCPPorts == [
        53
        8444
      ]
      && opened.networking.firewall.allowedUDPPorts == [ 53 ];
    "VRRP is let in with iptables" =
      lib.hasInfix "-i eth1 -p 112 -j nixos-fw-accept" opened.networking.firewall.extraCommands;
    "VRRP is let in with nftables" =
      lib.hasInfix ''iifname "eth1" meta l4proto 112 accept'' openedNftables.networking.firewall.extraInputRules;
    "the API and metrics open when told so" =
      everythingOpen.networking.firewall.allowedTCPPorts == [
        53
        8443
        8444
        9153
      ];

    "a secret in the Nix store is refused" = refuses {
      encryption_key_file = "${pkgs.writeText "key" "secret"}";
    };
    "a secret as a Nix path is refused" = refuses { api.private_key_file = ./module.nix; };
    "an unknown setting is refused" = refuses { api.lisen = [ ]; };
  };
  failed = lib.attrNames (lib.filterAttrs (_: holds: !holds) expectations);
in
if failed == [ ] then
  pkgs.runCommand "cadastre-module-test" { } "touch $out"
else
  throw "These do not hold: ${lib.concatStringsSep "; " failed}"
