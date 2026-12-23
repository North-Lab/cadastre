self:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  inherit (lib)
    mkEnableOption
    mkIf
    mkOption
    types
    ;

  cfg = config.services.cadastre;
  inherit (cfg) settings;

  addresses =
    example: description:
    mkOption {
      type = types.listOf types.str;
      inherit example description;
    };
  unsetAtFirst =
    type: example: description:
    mkOption {
      type = types.nullOr type;
      default = null;
      inherit example description;
    };
  # The type refuses a file in the Nix store, where every user can read it, and a Nix
  # path, which would be copied there.
  secretFile =
    example: description:
    mkOption {
      type = types.externalPath;
      inherit example;
      description = "${description} The user `cadastre` must be able to read it.";
    };

  # An empty table is an error in the bootstrap file, and TOML has no null. The second
  # pass takes out the tables that the first one emptied.
  withoutUnset = lib.filterAttrsRecursive (_: value: value != null && value != { });
  bootstrapFile = (pkgs.formats.toml { }).generate "cadastre-bootstrap.toml" (
    withoutUnset (withoutUnset settings)
  );

  portOf = address: lib.toInt (lib.last (lib.splitString ":" address));
  portsOf = addresses: lib.unique (map portOf addresses);
  dnsPorts = portsOf settings.dns.listen;
  apiPorts = portsOf settings.api.listen;
  metricsPorts = portsOf (lib.defaultTo [ ] settings.metrics.listen);
  clusterPorts = portsOf (lib.optional (settings.cluster.address != null) settings.cluster.address);

  hasVirtualIP = settings.virtual_ip.interface != null;
  capabilities =
    lib.optional (lib.any (port: port < 1024) (
      dnsPorts ++ apiPorts ++ metricsPorts ++ clusterPorts
    )) "CAP_NET_BIND_SERVICE"
    ++ lib.optionals hasVirtualIP [
      "CAP_NET_ADMIN"
      "CAP_NET_RAW"
    ];

  directories = [
    settings.data_dir
  ]
  ++ lib.optional (settings.snapshots.directory != null) settings.snapshots.directory;
in
{
  options.services.cadastre = {
    enable = mkEnableOption "a Cadastre node, which answers DNS";

    package = mkOption {
      type = types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.cadastre;
      defaultText = lib.literalExpression "cadastre.packages.\${system}.cadastre";
      description = "The Cadastre package.";
    };

    createCluster = mkOption {
      type = types.bool;
      default = true;
      description = ''
        Whether a node with an empty `data_dir` makes a new cluster. Turn this off on a
        node that is to join a cluster: its service then ends at once until somebody has
        run `cadastre join` or `cadastre restore` there.
      '';
    };

    settings = mkOption {
      description = ''
        The bootstrap file, `/etc/cadastre/bootstrap.toml`. docs/operating.md describes
        each setting.
      '';
      type = types.submodule {
        options = {
          data_dir = mkOption {
            type = types.externalPath;
            default = "/var/lib/cadastre";
            description = "Where the node keeps its state.";
          };
          encryption_key_file = secretFile "/run/secrets/cadastre/encryption-key" "The file with the cluster's encryption key.";
          node.id = mkOption {
            type = types.str;
            default = config.networking.hostName;
            defaultText = lib.literalExpression "config.networking.hostName";
            description = "The node's name in the cluster.";
          };
          api = {
            listen = addresses [ "192.0.2.1:8443" ] "IP addresses and ports for the API.";
            certificate_file = secretFile "/var/lib/acme/dns-1.example.com/fullchain.pem" "The API's TLS certificate chain.";
            private_key_file = secretFile "/var/lib/acme/dns-1.example.com/key.pem" "The private key of the certificate.";
          };
          dns.listen = addresses [ "192.0.2.1:53" ] "IP addresses and ports for DNS.";
          metrics.listen = unsetAtFirst (types.listOf types.str) [
            "192.0.2.1:9153"
          ] "IP addresses and ports for the metrics. Without them there are none.";
          cluster.address =
            unsetAtFirst types.str "192.0.2.1:8444"
              "The IP address and port where the other nodes reach this one.";
          virtual_ip.interface = unsetAtFirst types.str "ens18" ''
            The network interface on which this node can hold a virtual IP. Only with it
            does the service get the privileges that this needs.'';
          snapshots.directory =
            unsetAtFirst types.externalPath "/var/backups/cadastre"
              "Where the node writes its snapshots. Without it the node takes none.";
          emergency_admin.password_hash_file = secretFile "/run/secrets/cadastre/admin-hash" "The file with the output of `cadastre hash-password`.";
        };
      };
    };

    openFirewall = mkOption {
      type = types.bool;
      default = false;
      description = ''
        Whether to open the firewall for DNS, for the other nodes if there is a
        `cluster.address`, and for VRRP on `virtual_ip.interface` if there is one. The API
        and the metrics stay closed.
      '';
    };
    openFirewallForApi = mkEnableOption "access to the API through the firewall";
    openFirewallForMetrics = mkEnableOption "access to the metrics through the firewall";
  };

  config = mkIf cfg.enable {
    environment.etc."cadastre/bootstrap.toml".source = bootstrapFile;
    environment.systemPackages = [ cfg.package ];

    users.users.cadastre = {
      isSystemUser = true;
      group = "cadastre";
    };
    users.groups.cadastre = { };

    # `cadastre join` and `cadastre restore` need these before the service has run.
    systemd.tmpfiles.settings.cadastre = lib.genAttrs directories (_: {
      d = {
        user = "cadastre";
        group = "cadastre";
        mode = "0700";
      };
    });

    systemd.services.cadastre = {
      description = "Cadastre DNS";
      wantedBy = [ "multi-user.target" ];
      wants = [ "network-online.target" ];
      after = [ "network-online.target" ];
      restartTriggers = [ bootstrapFile ];
      unitConfig.RequiresMountsFor = directories;
      # DNS has to come back however often it failed.
      startLimitIntervalSec = 0;

      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} serve${
          lib.optionalString (!cfg.createCluster) " -no-new-cluster"
        }";
        User = "cadastre";
        Group = "cadastre";
        Restart = "always";
        RestartSec = 2;
        # 3 is the exit code of a node that waits to join. 4 is that of one that was removed
        # from its cluster, and 5 that of a version that is too old or too new for it. Both
        # would answer from old zones after each start.
        SuccessExitStatus = 3;
        RestartPreventExitStatus = [
          3
          4
          5
        ];

        AmbientCapabilities = capabilities;
        # Without a line for it, the unit would keep every capability in reach.
        CapabilityBoundingSet = if capabilities == [ ] then "" else capabilities;
        ReadWritePaths = directories;
        UMask = "0077";
        LimitNOFILE = 65536;

        # Netlink lists the network interfaces, and packet sockets announce a virtual IP.
        RestrictAddressFamilies = [
          "AF_UNIX"
          "AF_INET"
          "AF_INET6"
          "AF_NETLINK"
        ]
        ++ lib.optional hasVirtualIP "AF_PACKET";
        DevicePolicy = "closed";
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        NoNewPrivileges = true;
        PrivateDevices = true;
        PrivateTmp = true;
        ProtectClock = true;
        ProtectControlGroups = true;
        ProtectHome = true;
        ProtectHostname = true;
        ProtectKernelLogs = true;
        ProtectKernelModules = true;
        ProtectKernelTunables = true;
        ProtectProc = "invisible";
        ProtectSystem = "strict";
        RemoveIPC = true;
        RestrictNamespaces = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        SystemCallArchitectures = "native";
        SystemCallErrorNumber = "EPERM";
        SystemCallFilter = [
          "@system-service"
          "~@privileged"
        ];
      };
    };

    networking.firewall = lib.mkMerge [
      (mkIf cfg.openFirewall {
        allowedTCPPorts = dnsPorts ++ clusterPorts;
        allowedUDPPorts = dnsPorts;
      })
      (mkIf (cfg.openFirewall && hasVirtualIP) (
        if config.networking.nftables.enable then
          {
            extraInputRules = ''
              iifname "${settings.virtual_ip.interface}" meta l4proto 112 accept comment "VRRP of Cadastre"
            '';
          }
        else
          {
            extraCommands = ''
              ip46tables -A nixos-fw -i ${lib.escapeShellArg settings.virtual_ip.interface} -p 112 -j nixos-fw-accept
            '';
          }
      ))
      (mkIf cfg.openFirewallForApi { allowedTCPPorts = apiPorts; })
      (mkIf cfg.openFirewallForMetrics { allowedTCPPorts = metricsPorts; })
    ];
  };
}
