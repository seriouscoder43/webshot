{
  pkgs,
  inputs,
  ...
}: let
  go = import ./go.nix {inherit pkgs inputs;};
  images = import ../packaging/images.nix {inherit pkgs go;};
in {
  outputs.packaging = {inherit (go) pgmigrate assets;} // images;
}
