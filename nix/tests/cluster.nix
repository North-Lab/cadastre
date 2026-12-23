# Three nodes as Joe runs them, and a client on their network.
{
  pkgs,
  module,
  cadastre,
}:
let
  inherit (pkgs) lib;

  virtualIP = "192.168.1.53";
  password = "correct horse battery staple";

  # These are only for this test, so they may be in the Nix store. The nodes still get
  # them as files outside of it, as sops-nix would provide them.
  secrets = pkgs.runCommand "cadastre-test-secrets" { nativeBuildInputs = [ pkgs.openssl ]; } ''
    mkdir $out
    openssl rand -base64 32 >$out/encryption-key
    echo '${password}' | ${lib.getExe cadastre} hash-password >$out/admin-hash
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 3650 \
      -subj /CN=cadastre.test -addext subjectAltName=DNS:cadastre.test,IP:127.0.0.1 \
      -keyout $out/tls.key -out $out/tls.crt
  '';
  withSecrets = {
    systemd.services.test-secrets = {
      wantedBy = [ "multi-user.target" ];
      before = [ "cadastre.service" ];
      serviceConfig.Type = "oneshot";
      script = "install -D -m 0400 -o cadastre -t /run/secrets/cadastre ${secrets}/*";
    };
    services.cadastre.settings = {
      encryption_key_file = "/run/secrets/cadastre/encryption-key";
      api.certificate_file = "/run/secrets/cadastre/tls.crt";
      api.private_key_file = "/run/secrets/cadastre/tls.key";
      emergency_admin.password_hash_file = "/run/secrets/cadastre/admin-hash";
    };
  };

  node =
    { config, ... }:
    let
      address = config.networking.primaryIPAddress;
    in
    {
      imports = [
        module
        withSecrets
      ];
      services.cadastre = {
        enable = true;
        createCluster = config.networking.hostName == "dns1";
        openFirewall = true;
        settings = {
          api.listen = [
            "127.0.0.1:8443"
            "${address}:8443"
          ];
          dns.listen = [ "${address}:53" ];
          metrics.listen = [ "${address}:9153" ];
          cluster.address = "${address}:8444";
          virtual_ip.interface = "eth1";
          snapshots.directory = "/var/backups/cadastre";
        };
      };
    };
in
pkgs.testers.runNixOSTest {
  name = "cadastre-cluster";

  # The machines have fixed addresses, and waiting for others is slow without KVM.
  defaults.networking.useDHCP = lib.mkForce false;

  nodes = {
    dns1 = node;
    dns2 = node;
    dns3 = node;
    # The client's own node shows which privileges one without a virtual IP has.
    client = {
      imports = [
        module
        withSecrets
      ];
      services.cadastre = {
        enable = true;
        settings = {
          api.listen = [ "127.0.0.1:8443" ];
          dns.listen = [ "127.0.0.1:53" ];
        };
      };
      environment.systemPackages = [
        pkgs.dig
        pkgs.netcat
      ];
    };
  };

  testScript =
    { nodes, ... }:
    ''
      import json

      nodes = [dns1, dns2, dns3]
      addresses = {
          "dns1": "${nodes.dns1.networking.primaryIPAddress}",
          "dns2": "${nodes.dns2.networking.primaryIPAddress}",
          "dns3": "${nodes.dns3.networking.primaryIPAddress}",
      }
      bind_service, net_admin, net_raw = 1 << 10, 1 << 12, 1 << 13

      def api(node, path, body=None, method=None):
          send = f"--json '{json.dumps(body)}'" if body is not None else ""
          if method:
              send += f" --request {method}"
          answer = node.succeed(
              "curl --silent --show-error --fail-with-body --cacert ${secrets}/tls.crt"
              f" --user 'admin:${password}' {send} https://127.0.0.1:8443/v1/{path}"
          )
          return json.loads(answer) if answer else None

      def resolves(server):
          client.wait_until_succeeds(
              f"dig +tries=1 +time=1 +short @{server} www.home.example | grep -Fx 192.0.2.10", timeout=60
          )

      def wait_for_only_holder(among):
          holder = None
          def one_holds(_last):
              nonlocal holder
              states = {
                  node: [ip["state"] for ip in api(node, "virtual-ip-status")["virtual_ips"]]
                  for node in among
              }
              holders = [node for node in among if states[node] == ["holding"]]
              others_ready = all(states[node] == ["ready"] for node in among if node not in holders)
              if len(holders) != 1 or not others_ready:
                  return False
              holder = holders[0]
              return True
          retry(one_holds, timeout_seconds=60)
          return holder

      def require_privileges(node, expected):
          pid = node.succeed("systemctl show --property MainPID --value cadastre").strip()
          status = dict(
              line.split(":", 1) for line in node.succeed(f"cat /proc/{pid}/status").splitlines()
          )
          assert status["Uid"].split()[0] != "0", "the service runs as root"
          for kind in ["CapEff", "CapPrm", "CapBnd", "CapAmb"]:
              assert int(status[kind], 16) == expected, f"{node.name} has {kind} {status[kind]}"

      start_all()
      for machine in [dns1, client]:
          machine.wait_for_unit("cadastre.service")
          machine.wait_for_open_port(8443, "127.0.0.1")

      with subtest("the service has only the privileges that it needs"):
          require_privileges(client, bind_service)
          require_privileges(dns1, bind_service | net_admin | net_raw)

      with subtest("nodes that are to join make no cluster of their own"):
          for node in [dns2, dns3]:
              node.wait_until_succeeds("journalctl -u cadastre | grep 'it is in no cluster'")
              node.wait_until_succeeds("systemctl show --property ActiveState --value cadastre | grep -Fx inactive")

      with subtest("three nodes form a cluster"):
          for node in [dns2, dns3]:
              token = api(dns1, "join-tokens", {})["value"]
              node.succeed(f"echo {token} | sudo -u cadastre cadastre join {addresses['dns1']}:8444")
              node.succeed("systemctl start cadastre")
              node.wait_for_open_port(8443, "127.0.0.1")
          def all_active(_last):
              return [node["state"] for node in api(dns1, "nodes")["nodes"]] == ["active"] * 3
          retry(all_active, timeout_seconds=60)

      with subtest("every node resolves a name"):
          zone = api(dns1, "zones", {"name": "home.example"})["id"]
          api(dns2, f"zones/{zone}/record-sets", {
              "name": "www.home.example", "type": "A", "ttl": 300, "values": ["192.0.2.10"],
          })
          for address in addresses.values():
              resolves(address)

      with subtest("the firewall leaves the API and metrics closed"):
          dns1.succeed(f"curl --silent --fail --output /dev/null http://{addresses['dns1']}:9153/metrics")
          for port in [8443, 9153]:
              client.fail(f"nc -z -w 2 {addresses['dns1']} {port}")
          client.succeed(f"nc -z -w 2 {addresses['dns1']} 53")

      with subtest("the virtual IP moves when its holder is lost"):
          api(dns1, "virtual-ips", {"name": "lan", "address": "${virtualIP}", "virtual_router_id": 53})
          first = wait_for_only_holder(nodes)
          resolves("${virtualIP}")
          first.crash()
          rest = [node for node in nodes if node is not first]
          second = wait_for_only_holder(rest)
          resolves("${virtualIP}")

      with subtest("nodes take snapshots"):
          second.succeed("ls /var/backups/cadastre/*-scheduled.snapshot")

      with subtest("a node that was removed is not started again"):
          third = next(node for node in rest if node is not second)
          for node in [first, third]:
              api(second, f"nodes/{node.name}", method="DELETE")
          # A unit that waits for its restart has another substate.
          third.wait_until_succeeds("systemctl show --property SubState --value cadastre | grep -Fx failed", timeout=60)
          assert third.succeed("systemctl show --property ExecMainStatus --value cadastre").strip() == "4"
    '';
}
