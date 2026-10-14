let
  root = ../.;
  lock = builtins.fromJSON (builtins.readFile (root + "/devenv.lock"));
  sources = builtins.listToAttrs (
    map (name: {
      inherit name;
      value = builtins.fetchTree (builtins.removeAttrs lock.nodes.${name}.locked ["dir"]);
    }) (builtins.filter (name: lock.nodes.${name} ? locked) (builtins.attrNames lock.nodes))
  );
  pkgs = import sources.nixpkgs {};
  definition = import (root + "/devenv.nix") {
    inherit pkgs;
    inputs = sources;
    config.devenv.root = toString root;
  };
in
  definition.outputs
