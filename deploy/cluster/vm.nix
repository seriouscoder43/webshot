{
  config,
  pkgs,
  lib,
  cniTuning,
  modulesPath,
  ...
}: let
  settings = builtins.fromJSON (builtins.readFile ./vm.json);
  # Deletes the cluster with its local volumes. The next start of k3s creates it again.
  clusterDelete = pkgs.writeShellApplication {
    name = "webshot-cluster-delete";
    runtimeInputs = [config.services.k3s.package pkgs.systemd pkgs.coreutils];
    text = ''
      systemctl stop k3s.service
      k3s-killall.sh
      rm -rf /var/lib/rancher/k3s /var/lib/kubelet /etc/rancher/k3s/k3s.yaml
    '';
  };
in {
  imports = ["${modulesPath}/virtualisation/qemu-vm.nix"];
  system.stateVersion = "26.05";
  networking.hostName = "webshot-dev";
  # QEMU user networking forwards only the loopback SSH port to the guest. Node
  # traffic is filtered by the Cilium host firewall instead of iptables rules that
  # would also drop Pod traffic to the node.
  networking.firewall.enable = false;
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
      # The serial device of the virt machine on aarch64 is a PL011 UART.
      consoles = [
        (
          if pkgs.stdenv.hostPlatform.isAarch64
          then "ttyAMA0"
          else "ttyS0"
        )
      ];
      options = [
        "-display none"
        # Return pages the guest frees to the host instead of keeping the
        # VM's peak memory resident.
        "-device virtio-balloon-pci,free-page-reporting=on"
      ];
      # The qemu-vm.nix drives, except that on a Linux host the root disk
      # bypasses the host page cache. Otherwise the same blocks stay cached both
      # in the guest and on the host. macOS has no O_DIRECT; there QEMU opens the
      # disk with O_DSYNC instead, which keeps the host cache and makes every
      # write synchronous.
      drives = lib.mkForce [
        {
          name = "root";
          file = ''"$NIX_DISK_IMAGE"'';
          driveExtraOpts =
            lib.optionalAttrs config.virtualisation.host.pkgs.stdenv.hostPlatform.isLinux {cache = "none";}
            // {werror = "report";};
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
  };
  # K3s imports containerd drop-ins on each start, including after devDown.
  systemd.services.k3s.preStart = ''
    install -Dm755 ${cniTuning}/bin/tuning /opt/cni/bin/tuning
    install -Dm644 ${./capture.conflist} /etc/cni/webshot-capture-ipv4.d/capture.conflist
    install -Dm644 ${./capture.toml} /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/capture.toml
  '';
  services.k3s = {
    enable = true;
    role = "server";
    nodeName = "webshot-dev";
    nodeLabel = ["webshot.io/capture-node=true"];
    # Cilium replaces flannel and the network policy controller. The dev stack
    # uses none of the bundled ingress, load balancer, metrics or Helm addons.
    disable = ["traefik" "servicelb" "metrics-server"];
    extraFlags = [
      "--flannel-backend=none"
      "--disable-network-policy"
      "--disable-helm-controller"
      "--write-kubeconfig-mode=0600"
    ];
    extraKubeletConfig = {
      podPidsLimit = 256;
      containerLogMaxSize = "5Mi";
      containerLogMaxFiles = 2;
      imageGCHighThresholdPercent = 80;
      imageGCLowThresholdPercent = 70;
      imageMaximumGCAge = "24h";
    };
  };
  # The host pushes images and the node pulls them via localhost:5001.
  services.dockerRegistry = {
    enable = true;
    listenAddress = "127.0.0.1";
    port = 5001;
    enableDelete = true;
  };
  environment.etc."rancher/k3s/registries.yaml".text = builtins.toJSON {
    mirrors."localhost:5001".endpoint = ["http://127.0.0.1:5001"];
  };
  environment.systemPackages = [clusterDelete];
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
    before = ["sshd.service" "sshd-keygen.service"];
    requiredBy = ["sshd.service"];
    after = ["local-fs.target"];
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      UMask = "0077";
    };
    script = ''
      mkdir -p /var/lib/webshot-dev
      install -m 600 /sys/firmware/qemu_fw_cfg/by_name/opt/webshot.host-key/raw /var/lib/webshot-dev/authorized_keys
      install -m 600 /sys/firmware/qemu_fw_cfg/by_name/opt/webshot.guest-key/raw /var/lib/webshot-dev/ssh_host_ed25519_key
    '';
  };
}
