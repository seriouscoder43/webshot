{
  pkgs,
  inputs,
  ...
}: let
  go = import ./go.nix {inherit pkgs inputs;};
in {
  outputs.packaging = {inherit (go) pgmigrate assets browserClosure;};
}
