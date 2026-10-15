{
  pkgs,
  lib,
  modulesPath,
  ...
}: let
  settings = builtins.fromJSON (builtins.readFile ./vm.json);
  deployment = pkgs.runCommand "webshot-dev-deployment" {} ''
    mkdir -p $out/deploy/cluster
    cp ${./kind.yaml} $out/deploy/cluster/kind.yaml
    cp -r ${../registry} $out/deploy/registry
  '';
in {
  imports = ["${modulesPath}/virtualisation/qemu-vm.nix"];
  system.stateVersion = "26.05";
  networking.hostName = "webshot-dev";
  networking.firewall.allowedTCPPorts = [22];
  boot.kernelModules = ["qemu_fw_cfg" "overlay" "br_netfilter" "ip_tables" "ip6_tables" "iptable_nat" "ip6table_nat" "vxlan"];
  virtualisation = {
    memorySize = settings.memoryMiB;
    cores = settings.cores;
    diskSize = settings.diskMiB;
    diskImage = "./disk.qcow2";
    graphics = true;
    useNixStoreImage = true;
    mountHostNixStore = false;
    sharedDirectories = lib.mkForce {};
    # Mount the guest store directly, without a second bind mount.
    fileSystems = {
      "/nix/.ro-store".enable = false;
      "/nix/store" = lib.mkForce {
        device = "/dev/disk/by-label/nix-store";
        fsType = "erofs";
        neededForBoot = true;
        options = ["ro"];
      };
    };
    forwardPorts = [
      {
        host.address = "127.0.0.1";
        host.port = settings.sshPort;
        guest.port = 22;
      }
    ];
    qemu = {
      forceAccel = true;
      enableSharedMemory = false;
      consoles = ["ttyS0"];
      options = [
        "-display none"
        # Return pages the guest frees to the host instead of keeping the
        # VM's peak memory resident.
        "-device virtio-balloon-pci,free-page-reporting=on"
      ];
      # The qemu-vm.nix drives, except that the root disk bypasses the host page
      # cache. Otherwise the same blocks stay cached both in the guest and on the
      # host.
      drives = lib.mkForce [
        {
          name = "root";
          file = ''"$NIX_DISK_IMAGE"'';
          driveExtraOpts.cache = "none";
          driveExtraOpts.werror = "report";
          deviceExtraOpts.bootindex = "1";
          deviceExtraOpts.serial = "root";
        }
        {
          name = "nix-store";
          file = ''"$TMPDIR"/store.img'';
          deviceExtraOpts.bootindex = "2";
          driveExtraOpts.format = "raw";
        }
      ];
    };
    docker.enable = true;
  };
  environment.systemPackages = [pkgs.kind pkgs.docker-compose pkgs.jq];
  environment.etc.webshot-dev.source = deployment;
  users.users.root.hashedPassword = "!";
  services.openssh = {
    enable = true;
    authorizedKeysInHomedir = false;
    authorizedKeysFiles = lib.mkForce ["/var/lib/webshot-dev/authorized_keys"];
    hostKeys = [
      {
        path = "/var/lib/webshot-dev/ssh_host_ed25519_key";
        type = "ed25519";
      }
    ];
    settings = {
      PermitRootLogin = "prohibit-password";
      PasswordAuthentication = false;
      KbdInteractiveAuthentication = false;
      AllowAgentForwarding = false;
      X11Forwarding = false;
    };
  };
  systemd.services.webshot-dev-bootstrap = {
    wantedBy = ["multi-user.target"];
    before = ["sshd.service" "sshd-keygen.service" "docker.service"];
    requiredBy = ["sshd.service" "docker.service"];
    after = ["local-fs.target"];
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      UMask = "0077";
    };
    script = ''
      mkdir -p /var/lib/webshot-dev
      cp -rL /etc/webshot-dev/. /var/lib/webshot-dev/
      install -m 600 /sys/firmware/qemu_fw_cfg/by_name/opt/webshot.host-key/raw /var/lib/webshot-dev/authorized_keys
      install -m 600 /sys/firmware/qemu_fw_cfg/by_name/opt/webshot.guest-key/raw /var/lib/webshot-dev/ssh_host_ed25519_key
    '';
  };
}
