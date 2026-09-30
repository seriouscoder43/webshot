{
  pkgs,
  inputs,
  ...
}: let
  go = import ./go.nix {inherit pkgs inputs;};
in {
  outputs.webshot = go.webshot;
  packages = [pkgs.go_1_27 pkgs.gopls pkgs.gcc pkgs.binutils (pkgs.python3.withPackages (p: [p.pyyaml]))] ++ go.runtimePackages;
  env.CGO_ENABLED = "0";
}
