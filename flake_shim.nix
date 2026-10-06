let
  inherit
    (builtins)
    attrNames
    filter
    fromJSON
    listToAttrs
    pathExists
    readFile
    ;

  nodeToValue = nodes: name: let
    node = nodes.${name};
    src = fetchTree node.locked;
    isNixpkgs =
      pathExists (src + "/lib/default.nix")
      && pathExists (src + "/pkgs/top-level/default.nix");
    lib = import (src + "/lib");
  in
    if isNixpkgs
    then
      src
      // {
        inherit lib;
        legacyPackages = lib.genAttrs lib.systems.flakeExposed (system: import src {inherit system;});
      }
    else src;

  mkInputs = lockFile: let
    lock = fromJSON (readFile lockFile);
    names = filter (name: name != lock.root) (attrNames lock.nodes);
  in
    listToAttrs (map (name: {
        inherit name;
        value = nodeToValue lock.nodes name;
      })
      names);
in {
  outputs = {
    lockFile,
    root,
  }: let
    inputs = mkInputs lockFile;
    systems = inputs.nixpkgs.lib.systems.flakeExposed;
    forEachSystem = inputs.nixpkgs.lib.genAttrs systems;
    packages = forEachSystem (system: let
      project = import "${root}/devenv.nix" {
        inherit inputs;
        pkgs = inputs.nixpkgs.legacyPackages.${system};
        config.devenv.root = root;
      };
    in
      project.outputs.packaging
      // {
        default = project.outputs.webshot;
        webshot = project.outputs.webshot;
      });
  in {
    inherit packages;
  };
}
